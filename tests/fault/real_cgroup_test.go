//go:build linux

// 真实 cgroup OOM 用例（task-162）：systemd 用户瞬时 scope 施加 MemoryMax=32M +
// MemorySwapMax=0 + OOMPolicy=continue，scope 内跑的是真实构建的插件二进制的生产
// 包装执行模式（`<bin> __task-run <runlog> <name> <command>`）：wrapper 用 /bin/sh -c
// 先把 cgroup 限额写进证据文件，再拉起 python3 触碰 128 MiB 匿名内存，内核 OOM killer
// 以 SIGKILL 终止它；sh 在 hog 死后继续执行，把退出状态与 memory.events 落进证据。
// 断言：
//  1. 内核事实可查：scope 内 memory.max=33554432、memory.swap.max=0、
//     hog 退出状态 137（128+SIGKILL）、memory.events oom_kill≥1；
//  2. 生产包装命令退出码 137，runlog 记录 ExitCode=137 / Mode=scheduled /
//     TimedOut=false——失败如实落盘，不静默成功、不误归因为超时；
//  3. hog 的 PID 来自 runlog 的 output_head（生产产物，不是测试构造），
//     scope 结束后已被回收（kill(pid,0)=ESRCH）；
//  4. 瞬时 scope 的 cgroup 目录被 systemd 卸载，无残留。
//
// OOMPolicy=continue 是必须的：systemd 在 scope 发生 OOM 后默认会把单元置为 failed
// 并向剩余进程发 SIGTERM，continue 让单元留在运行态直到 sh 自己退出，证据才完整。
//
// 依赖 systemd 用户管理器（systemd-run --user）与 python3（内存分配器）；环境不具备时
// skip 并打印复现命令与原文——skip 不是通过，真实注入由
// `KORE_REAL_FAULT=1 go test -count=1 ./tests/fault/...` 单独验收。
package fault

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const (
	// realCgroupMemoryMax 是瞬时 scope 的内存上限（与任务口径一致）。
	realCgroupMemoryMax = "32M"
	// realCgroupMemoryBytes 是 32M 的字节数，用于核对 scope 内 memory.max 实际生效值。
	realCgroupMemoryBytes = 32 << 20
	// realCgroupHogBytes 是替身触碰的匿名内存：远大于 32M 限额，保证触发内核 OOM。
	realCgroupHogBytes = 128 << 20
	// realCgroupKilledStatus 是 shell 观察到的「子进程被 SIGKILL 终止」退出状态（128+9）。
	realCgroupKilledStatus = 137
	// realCgroupScopeBudget 是等待瞬时 scope 结束的上限。
	realCgroupScopeBudget = 30 * time.Second
)

// realCgroupSupport 是 cgroup 用例依赖的用户态命令绝对路径。
type realCgroupSupport struct {
	systemdRun string
}

// requireRealCgroupSupport 做真实注入前的环境探测：门控、命令、用户会话变量、
// cgroup v2，并在一个一次性 scope 上核对 MemoryMax=32M 确实生效。任何一项不满足
// 都 skip 并打印原因与复现命令，不把环境缺失伪装成通过。
func requireRealCgroupSupport(t *testing.T) realCgroupSupport {
	t.Helper()
	requireRealFault(t)
	support := realCgroupSupport{
		systemdRun: requireBin(t, "systemd-run",
			"复现命令 `systemd-run --user --scope -p MemoryMax=32M -p MemorySwapMax=0 -- python3 -c 'a=b\"x\"*(128<<20)'`"),
	}
	requireBin(t, "python3", "复现命令 `python3 -c 'a=b\"x\"*(128<<20)'`")

	if strings.TrimSpace(os.Getenv("XDG_RUNTIME_DIR")) == "" || strings.TrimSpace(os.Getenv("DBUS_SESSION_BUS_ADDRESS")) == "" {
		skipRealFault(t, fmt.Sprintf(
			"不可用环境：缺少 systemd 用户会话变量（XDG_RUNTIME_DIR=%q，DBUS_SESSION_BUS_ADDRESS=%q）；"+
				"复现命令 `systemd-run --user --scope -p MemoryMax=32M -p MemorySwapMax=0 -- true`",
			os.Getenv("XDG_RUNTIME_DIR"), os.Getenv("DBUS_SESSION_BUS_ADDRESS")))
	}
	var stat syscall.Statfs_t
	if err := syscall.Statfs("/sys/fs/cgroup", &stat); err != nil || stat.Type != 0x63677270 {
		skipRealFault(t, fmt.Sprintf(
			"不可用环境：/sys/fs/cgroup 不是 cgroup v2（err=%v，type=%#x）；本用例依赖 cgroup v2 的 memory.max 与 memory.events",
			err, stat.Type))
	}

	// 预检：用户管理器可达，且 scope 上两个内存属性真的落进 cgroup。
	probeUnit := fmt.Sprintf("kore-cron-cgroup-probe-%d-%d", os.Getpid(), time.Now().UnixNano())
	probe := `cgroup_path=$(sed -n 's/^0:://p' /proc/self/cgroup); cat "/sys/fs/cgroup$cgroup_path/memory.max"`
	out, err := exec.Command(support.systemdRun, "--user", "--quiet", "--collect", "--scope",
		"--unit="+probeUnit, "-p", "MemoryMax="+realCgroupMemoryMax, "-p", "MemorySwapMax=0",
		"-p", "OOMPolicy=continue", "--", "sh", "-c", probe).CombinedOutput()
	if err != nil {
		skipRealFault(t, fmt.Sprintf(
			"不可用环境：systemd-run --user --scope 预检失败（退出 %v；原文：%s）；"+
				"复现命令 `systemd-run --user --scope -p MemoryMax=32M -p MemorySwapMax=0 -- sh -c 'cat /sys/fs/cgroup$(sed -n \"s/^0:://p\" /proc/self/cgroup)/memory.max'`",
			err, lastLine(string(out))))
	}
	if got := strings.TrimSpace(string(out)); got != strconv.Itoa(realCgroupMemoryBytes) {
		skipRealFault(t, fmt.Sprintf(
			"不可用环境：瞬时 scope 的 memory.max=%q，期望 %d（限额未生效）；原文：%s",
			got, realCgroupMemoryBytes, lastLine(string(out))))
	}
	return support
}

// TestRealCgroupOOMWrapperTaskRun 真实 cgroup 内存超限：插件二进制的生产包装命令
// 在 scope 内被内核 OOM 杀掉 hog，退出码 137 + runlog 如实落盘 + 内核事实五条全查。
func TestRealCgroupOOMWrapperTaskRun(t *testing.T) {
	support := requireRealCgroupSupport(t)

	dir := t.TempDir()
	evidence := filepath.Join(dir, "evidence.txt")
	logDir := filepath.Join(dir, "runlog")
	logPath := filepath.Join(logDir, realRunlogFileName)
	binary := buildCronBinary(t, "")

	// wrapper 在 scope 内执行的命令：证据路径只出现一次（e='<路径>'，否则超过
	// wrapper 的 512 字节命令上限）。两个约束来自实测：
	//  1. systemd-run --scope 按 systemd.exec 规则展开参数（`$$` 变字面 `$`），
	//     所以进程证据一律用 python 自己打印的 py_pid，不依赖 shell 的 $$；
	//  2. 命令必须以 `exit $st` 结尾——否则 sh 在 hog 被杀后继续执行收尾命令、
	//     以 0 退出，生产 wrapper 会把这次执行记成 exit_code=0（实测确认）。
	// 命令先记录 cgroup 事实（证明它真的在 32M scope 内），再起 python3 触碰
	// 128 MiB 触发内核 OOM；sh 在 hog 死后把 hog 退出状态与 memory.events 落盘，
	// 最后以 hog 的退出状态退出。命令长度受 wrapper 校验（≤512 字节）。
	command := fmt.Sprintf(`e=%s;cg=/sys/fs/cgroup$(sed -n 's/^0:://p' /proc/self/cgroup);{ echo "cgroup=$cg"; echo "memory.max=$(cat "$cg/memory.max")"; echo "memory.swap.max=$(cat "$cg/memory.swap.max")"; }>"$e";python3 -c 'import os;print("py_pid=%%d"%%os.getpid(),flush=True);a=b"x"*(%d)';st=$?;{ echo "hog_status=$st";awk '/oom_kill/{print "oom_kill="$2}' "$cg/memory.events"; }>>"$e";exit $st`,
		quoteShellArg(evidence), realCgroupHogBytes)
	if len(command) > 512 {
		t.Fatalf("cgroup 证据命令 %d 字节超过 wrapper 的 512 字节上限，需精简命令", len(command))
	}

	unit := fmt.Sprintf("kore-cron-cgroup-%d-%d", os.Getpid(), time.Now().UnixNano())
	cmd := exec.Command(support.systemdRun, "--user", "--quiet", "--collect", "--scope",
		"--unit="+unit, "-p", "MemoryMax="+realCgroupMemoryMax, "-p", "MemorySwapMax=0",
		"-p", "OOMPolicy=continue", "--", binary, "__task-run", logPath, "real-cgroup-task", command)
	var scopeOutput strings.Builder
	cmd.Stdout = &scopeOutput
	cmd.Stderr = &scopeOutput
	if err := cmd.Start(); err != nil {
		t.Fatalf("启动真实 cgroup scope 失败：%v", err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	// 证据 1：scope 内替身已记录自身与限额（scope 真的在跑）。
	waitEvidenceField(t, evidence, "memory.max", realRunnerReadyTimeout)

	// 等待 scope 结束：wrapper 的退出码必须是 137（128+SIGKILL）。
	var waitErr error
	select {
	case waitErr = <-done:
	case <-time.After(realCgroupScopeBudget):
		t.Fatalf("真实 cgroup scope 在 %s 内未结束（挂住）：%s", realCgroupScopeBudget, scopeOutput.String())
	}
	exitErr, ok := waitErr.(*exec.ExitError)
	if !ok || exitErr.ExitCode() != realCgroupKilledStatus {
		t.Fatalf("真实 scope 退出状态 = %v（期望 exit %d）：%s", waitErr, realCgroupKilledStatus, scopeOutput.String())
	}

	// 证据 2：内核事实（全部来自 /sys/fs/cgroup 与 shell 的 wait 状态，不是测试构造）。
	fields := readEvidence(t, evidence)
	if got := fields["memory.max"]; got != strconv.Itoa(realCgroupMemoryBytes) {
		t.Fatalf("scope 内 memory.max = %q，期望 %d（限额未生效）", got, realCgroupMemoryBytes)
	}
	if got := fields["memory.swap.max"]; got != "0" {
		t.Fatalf("scope 内 memory.swap.max = %q，期望 0（swap 未关闭）", got)
	}
	if got := fields["hog_status"]; got != strconv.Itoa(realCgroupKilledStatus) {
		t.Fatalf("内存 hog 退出状态 = %q，期望 %d（未被 SIGKILL）", got, realCgroupKilledStatus)
	}
	oomKill, err := strconv.Atoi(fields["oom_kill"])
	if err != nil || oomKill < 1 {
		t.Fatalf("memory.events oom_kill = %q（期望 ≥1；证据：%v）", fields["oom_kill"], fields)
	}

	// 证据 3：生产包装路径。runlog 记录 ExitCode=137 / Mode=scheduled / TimedOut=false，
	// hog 的 PID 来自 runlog 的 output_head（生产产物）——scope 结束后已被回收。
	entry := requireSingleRunlogEntry(t, logDir)
	if entry.ExitCode != realCgroupKilledStatus {
		t.Fatalf("runlog 记录 exit_code=%d，期望 %d（失败必须如实落盘）：%+v", entry.ExitCode, realCgroupKilledStatus, entry)
	}
	if entry.TimedOut {
		t.Fatalf("runlog 把内核 OOM 记成超时（归因失真）：%+v", entry)
	}
	if entry.Mode != "scheduled" {
		t.Fatalf("runlog mode=%q，期望 scheduled：%+v", entry.Mode, entry)
	}
	if !strings.Contains(entry.OutputHead, "py_pid=") {
		t.Fatalf("runlog output_head 未保留 hog 的 py_pid 证据：%q", entry.OutputHead)
	}
	pyLine := strings.TrimSpace(strings.SplitN(strings.TrimSpace(entry.OutputHead), "\n", 2)[0])
	pyPID, err := strconv.Atoi(strings.TrimPrefix(pyLine, "py_pid="))
	if err != nil || pyPID <= 0 {
		t.Fatalf("解析 hog PID 失败：%q（%v）", entry.OutputHead, err)
	}
	requireProcessReaped(t, pyPID)

	// 证据 4：瞬时 scope 的 cgroup 目录被 systemd 卸载，无残留。
	cgroupPath := strings.TrimPrefix(strings.TrimSpace(fields["cgroup"]), "/")
	if cgroupPath == "" {
		t.Fatalf("scope 未记录 cgroup 路径：%v", fields)
	}
	deadline := time.Now().Add(realCgroupScopeBudget)
	for {
		if _, err := os.Stat(filepath.Join("/sys/fs/cgroup", cgroupPath)); os.IsNotExist(err) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("瞬时 scope 的 cgroup 目录 %s 未被 systemd 卸载（残留）", cgroupPath)
		}
		time.Sleep(50 * time.Millisecond)
	}

	t.Logf("真实 cgroup OOM 证据：scope=%s memory.max=%s memory.swap.max=0；"+
		"hog（py_pid=%d）被 SIGKILL（退出状态 %d，memory.events oom_kill=%d）；"+
		"生产包装命令退出码 137、runlog 记录 exit_code=137 mode=scheduled；kill(py_pid,0)=ESRCH；scope 无残留",
		unit, fields["memory.max"], pyPID, realCgroupKilledStatus, oomKill)
}

// quoteShellArg 把路径单引号转义，嵌入 sh 命令时保持字面量。
func quoteShellArg(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}
