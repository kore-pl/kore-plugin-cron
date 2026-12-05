//go:build linux

// 真实 cgroup 内存软限用例（task-162 重写）：资源红线是目标，不是斩杀线。
//
// 旧实现用 systemd 瞬时 scope 施加 MemoryMax=32M + MemorySwapMax=0，再用 128 MiB
// 触碰导致内核 memcg OOM，插件进程被 SIGKILL、systemd 记 Result=oom-kill。这与
// 「被动被杀在任何情况下都不允许」冲突。
//
// 新实现只施加 memory.high 软限（公共基础设施见 cgroup_softlimit_test.go）：
//  1. 在当前进程所属 cgroup 的可写祖先上直接建委派子树（不经 systemd-run），
//     memory.max / memory.swap.max 显式钉在 max——内核没有可执行的斩杀线；
//  2. 用小启动器在 exec 前把自己登记进子树，保证任务从启动起就在软限内；
//  3. 生产包装命令 `__task-run` 跑一个会分配 32 MiB、再以可控退出码 3 结束的任务；
//  4. 断言内核高水位事件真的发生（节流 / 回收），但 oom / oom_kill 恒为 0，
//     且生产包装把退出码 3 如实落进 runlog（不静默成功、不误记为超时）。
//
// 依赖 cgroup v2 + 已委派 memory 控制器的祖先；环境不具备时 skip 并打印原因。
// 真实注入仍由 KORE_REAL_FAULT=1 门控，单独验收命令：
// `KORE_REAL_FAULT=1 go test -count=1 -run TestRealCgroup ./tests/fault/`
package fault

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	// cgroupHeadroom 是软限余量：任务随后分配 32 MiB，必然越过软限触发节流。
	cgroupHeadroom = 4 << 20
	// cgroupEventTimeout 是等待内核高水位事件的预算。
	cgroupEventTimeout = 15 * time.Second
	// cgroupTaskBudget 是等待生产包装结束的上限。
	cgroupTaskBudget = 30 * time.Second
	// cgroupTaskExit 是任务命令的可控非零退出码（不是信号终止）。
	cgroupTaskExit = 3
	// cgroupTaskCommandMax 与 croncore 的 maxCommandLen 同值（该常量未导出）。
	cgroupTaskCommandMax = 512
)

// writeTaskLauncher 写一个启动器：先把自己（exec 后 pid 不变）登记进委派子树，
// 等测试写好 memory.high 并放行后再 exec 生产包装入口，消除“先跑起来再移入”的竞态。
// 返回启动器路径与放行文件路径：测试在软限就绪后创建放行文件。
func writeTaskLauncher(t *testing.T, binary, cgroupDir, logPath, name, command string) (string, string) {
	t.Helper()
	release := filepath.Join(t.TempDir(), "release")
	body := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$$" > %s
i=0
while [ ! -e %s ] && [ $i -lt 500 ]; do sleep 0.02; i=$((i+1)); done
exec %s __task-run %s %s %s
`, quoteShellArg(filepath.Join(cgroupDir, "cgroup.procs")), quoteShellArg(release),
		quoteShellArg(binary), quoteShellArg(logPath), quoteShellArg(name), quoteShellArg(command))
	launcher := writeExecutable(t, filepath.Join(t.TempDir(), "launcher.sh"), body)
	return launcher, release
}

// TestRealCgroupMemoryHighWrapperTaskRun 真实 cgroup 内存软限（生产包装路径）：
// 委派子树内只收紧 memory.high，`__task-run` 跑一个先分配 32 MiB、再以退出码 3
// 结束的任务；断言内核发生高水位节流、oom/oom_kill 恒为 0、生产包装如实记录退出码 3。
func TestRealCgroupMemoryHighWrapperTaskRun(t *testing.T) {
	requireRealFault(t)
	python3 := requireBin(t, "python3", "复现命令 `python3 -c 'a=bytearray(32<<20)'`")
	cgroupDir := createFaultCgroup(t, "cron")

	dir := t.TempDir()
	logDir := filepath.Join(dir, "runlog")
	logPath := filepath.Join(logDir, realRunlogFileName)
	binary := buildCronBinary(t, "")

	// 任务命令：分配 32 MiB（触发高水位节流），打印 PID 作为生产输出证据，
	// 再以可控的非零退出码结束——验证的是失败如实落盘，不依赖内核 OOM。
	command := fmt.Sprintf(`%s -c 'import os; a=bytearray(%d); print("py_pid=%%d"%%os.getpid(), flush=True); raise SystemExit(%d)'`,
		quoteShellArg(python3), 32<<20, cgroupTaskExit)
	if len(command) > cgroupTaskCommandMax {
		t.Fatalf("任务命令 %d 字节超过 wrapper 的 %d 字节上限", len(command), cgroupTaskCommandMax)
	}

	launcher, release := writeTaskLauncher(t, binary, cgroupDir, logPath, "real-cgroup-high", command)
	cmd := exec.Command(launcher)
	var output strings.Builder
	cmd.Stdout = &output
	cmd.Stderr = &output
	if err := cmd.Start(); err != nil {
		t.Fatalf("启动委派子树任务失败：%v", err)
	}

	// 启动器已把自己登记进子树：此时收紧软限，任务随后才真正执行。
	waitPidInCgroup(t, cgroupDir, cmd.Process.Pid, 5*time.Second)
	current := readMemoryCurrent(t, cgroupDir)
	high := current + cgroupHeadroom
	writeMemoryHigh(t, cgroupDir, high)
	t.Logf("真实 cgroup v2 软限已生效: %s memory.high=%d（当前 %d + %d 字节），memory.max=max",
		cgroupDir, high, current, cgroupHeadroom)
	if err := os.WriteFile(release, []byte("go"), 0o644); err != nil {
		t.Fatalf("放行任务失败：%v", err)
	}

	// 等生产包装结束：必须是可控退出码 3，不是被信号终止。
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var waitErr error
	select {
	case waitErr = <-done:
	case <-time.After(cgroupTaskBudget):
		t.Fatalf("委派子树任务在 %s 内未结束（挂住）：%s", cgroupTaskBudget, output.String())
	}
	exitErr, ok := waitErr.(*exec.ExitError)
	if !ok || exitErr.ExitCode() != cgroupTaskExit {
		t.Fatalf("生产包装退出状态 = %v，期望可控 exit %d（不是被信号杀）：%s",
			waitErr, cgroupTaskExit, output.String())
	}

	// 内核事实：软限真的触发（节流 / 回收），但没有任何 OOM 斩杀。
	events := readCgroupEvents(t, cgroupDir)
	if events.High < 1 {
		t.Fatalf("memory.events high=%d，期望 ≥1（软限未触发，用例没有验证到节流）\n%s",
			events.High, events.raw)
	}
	if events.OOM != 0 || events.OOMKill != 0 {
		t.Fatalf("软限期间出现 OOM 事件（违反资源红线）：oom=%d oom_kill=%d\n%s",
			events.OOM, events.OOMKill, events.raw)
	}
	if pids := cgroupPids(cgroupDir); len(pids) != 0 {
		t.Fatalf("任务结束后子树仍有残留进程：%v", pids)
	}

	// 生产包装：退出码如实落盘，不静默成功、不误归因为超时。
	entry := requireSingleRunlogEntry(t, logDir)
	if entry.ExitCode != cgroupTaskExit {
		t.Fatalf("runlog 记录 exit_code=%d，期望 %d（失败必须如实落盘）：%+v", entry.ExitCode, cgroupTaskExit, entry)
	}
	if entry.TimedOut {
		t.Fatalf("runlog 把非零退出记成超时（归因失真）：%+v", entry)
	}
	if entry.Mode != "scheduled" {
		t.Fatalf("runlog mode=%q，期望 scheduled：%+v", entry.Mode, entry)
	}
	if !strings.Contains(entry.OutputHead, "py_pid=") {
		t.Fatalf("runlog output_head 未保留任务 PID 证据：%q", entry.OutputHead)
	}
	pyLine := strings.TrimSpace(strings.SplitN(strings.TrimSpace(entry.OutputHead), "\n", 2)[0])
	pyPID, err := strconv.Atoi(strings.TrimPrefix(pyLine, "py_pid="))
	if err != nil || pyPID <= 0 {
		t.Fatalf("解析任务 PID 失败：%q（%v）", entry.OutputHead, err)
	}
	requireProcessReaped(t, pyPID)

	t.Logf("软限事实：memory.high=%d high=%d（节流次数）oom=%d oom_kill=%d；"+
		"生产包装退出码 %d、runlog exit_code=%d mode=%s；kill(py_pid=%d,0)=ESRCH；子树无残留进程",
		high, events.High, events.OOM, events.OOMKill, cgroupTaskExit, entry.ExitCode, entry.Mode, pyPID)
}

// quoteShellArg 把路径单引号转义，嵌入 sh 命令时保持字面量。
func quoteShellArg(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}
