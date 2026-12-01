//go:build linux

// 真实 SIGKILL 用例（task-162）：计划命令替身是生产执行路径真实拉起的子进程，
// 测试从外部 kill -9（等价于运维强杀 / oom-killer 之外的信号死亡），断言：
//  1. 手动执行路径（store.Run → executeEntry）：RunResult 不静默成功——ExitCode=137
//     （本机 /bin/sh 是 dash，`sh -c <替身>` 不做 exec 优化，替身被信号杀死后 sh
//     以 128+9 上报）、TimedOut=false（不落到超时归因）、stderr 原文保留（错误可读）；
//  2. 定时执行路径（生产包装命令 croncore.RunTaskMode）：进程退出码 137，
//     runlog 记录 ExitCode=137 / Mode=scheduled——失败如实落盘，不留"成功"假象；
//  3. 被杀替身被生产 Wait 回收（kill(pid,0)=ESRCH）；
//  4. 全程不 panic，落盘面只用 KORE_CRON_FILE / KORE_CRON_RUNLOG_DIR 隔离目录。
//
// 门控：默认 `go test` 打印 skip 原因后跳过；真实注入由
// `KORE_REAL_FAULT=1 go test -count=1 ./tests/fault/...` 单独验收。
package fault

import (
	"context"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/pengtang1024/kore-plugin-cron/internal/croncore"
)

// TestRealKill9ScheduledCommandManualRun 真实 SIGKILL（手动执行路径）：生产
// executeEntry 拉起真实子进程，测试从外部 kill -9 → ExitCode=137 + 无静默成功。
func TestRealKill9ScheduledCommandManualRun(t *testing.T) {
	requireRealFault(t)
	requireBin(t, "sleep", "复现命令 `sh -c 'printf \"%s\\n\" \"$$\" > runner.pid; exec sleep 5'` + `kill -9 <pid>`")

	root := t.TempDir()
	scriptDir := t.TempDir()
	standin := writeExecutable(t, filepath.Join(scriptDir, "real-kill-standin.sh"), realKillStandin("等待外部 SIGKILL"))
	cronFile := filepath.Join(root, "crontab")
	realKillFixtureCrontab(t, cronFile, standin, "real-kill-fixture")
	isolateStateEnv(t, root, cronFile)

	store := croncore.NewStore()
	out := callRunAsync(store, croncore.RunParams{Index: intPtr(0)}, context.Background())
	pid := waitPIDFile(t, filepath.Join(scriptDir, "runner.pid"))

	// 先证真：进程活着才谈得上「被 kill -9 杀死」。
	requirePIDAlive(t, pid)
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatalf("kill -9 真实子进程 pid=%d 失败：%v", pid, err)
	}

	outcome := awaitRun(t, out)
	if outcome.err != nil {
		t.Fatalf("生产路径把信号死亡抛成 error（应放进 RunResult 展示）：%v", outcome.err)
	}
	result := outcome.result
	if result == nil {
		t.Fatal("store.Run 返回 nil 结果")
	}
	// 「无静默成功」：信号死亡必须以非零退出码可见，且不落到超时归因。
	if result.ExitCode != realSignalKilledExit {
		t.Fatalf("ExitCode = %d，期望 %d（dash 上报 128+SIGKILL；started=%v output=%q）",
			result.ExitCode, realSignalKilledExit, result.Started, result.Output)
	}
	if result.TimedOut {
		t.Fatalf("信号死亡被归因为超时（TimedOut=true），归因失真：%+v", result)
	}
	if !result.Started {
		t.Fatalf("任务未标记已启动：%+v", result)
	}
	if !strings.Contains(result.Output, "等待外部 SIGKILL") {
		t.Fatalf("错误不可读：RunResult.Output 未保留替身 stderr 原文：%q", result.Output)
	}

	entry := requireSingleRunlogEntry(t, filepath.Join(root, "runlog"))
	if entry.ExitCode != realSignalKilledExit {
		t.Fatalf("runlog 记录 exit_code=%d，期望 %d（失败必须如实落盘）：%+v", entry.ExitCode, realSignalKilledExit, entry)
	}
	if entry.TimedOut {
		t.Fatalf("runlog 把信号死亡记成超时：%+v", entry)
	}
	if entry.Mode != "manual" {
		t.Fatalf("runlog mode=%q，期望 manual：%+v", entry.Mode, entry)
	}
	if entry.TaskName != "real-kill-fixture" {
		t.Fatalf("runlog task_name=%q，期望 real-kill-fixture：%+v", entry.TaskName, entry)
	}
	requireProcessReaped(t, pid)

	t.Logf("真实 SIGKILL 证据（手动路径）：生产 executeEntry 拉起真实子进程 pid=%d 并 kill -9；"+
		"store.Run 返回 ExitCode=%d / TimedOut=false（%q）；runlog 记录 exit_code=%d mode=manual；"+
		"kill(pid,0)=ESRCH；隔离 crontab=%s",
		pid, result.ExitCode, strings.TrimSpace(result.Output), entry.ExitCode, cronFile)
}

// TestRealKill9ScheduledCommandWrapperRun 真实 SIGKILL（定时执行路径）：生产包装
// 命令 RunTaskMode 拉起真实子进程，测试从外部 kill -9 → 退出码 137 + runlog 如实落盘。
func TestRealKill9ScheduledCommandWrapperRun(t *testing.T) {
	requireRealFault(t)
	requireBin(t, "sleep", "复现命令 `sh -c 'printf \"%s\\n\" \"$$\" > runner.pid; exec sleep 5'` + `kill -9 <pid>`")

	scriptDir := t.TempDir()
	standin := writeExecutable(t, filepath.Join(scriptDir, "real-kill-standin.sh"), realKillStandin("等待外部 SIGKILL"))
	logDir := t.TempDir()
	logPath := filepath.Join(logDir, realRunlogFileName)

	out := callTaskRunAsync([]string{"__task-run", logPath, "real-kill-wrapper", standin})
	pid := waitPIDFile(t, filepath.Join(scriptDir, "runner.pid"))

	requirePIDAlive(t, pid)
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatalf("kill -9 真实子进程 pid=%d 失败：%v", pid, err)
	}

	outcome := awaitTaskRun(t, out)
	if !outcome.handled {
		t.Fatal("RunTaskMode 未识别 __task-run 模式")
	}
	if outcome.code != realSignalKilledExit {
		t.Fatalf("包装命令退出码 = %d，期望 %d（stderr=%q stdout=%q）",
			outcome.code, realSignalKilledExit, outcome.stderr, outcome.stdout)
	}
	if !strings.Contains(outcome.stderr+outcome.stdout, "等待外部 SIGKILL") {
		t.Fatalf("失败不可读：包装命令输出未保留替身 stderr 原文：stderr=%q stdout=%q", outcome.stderr, outcome.stdout)
	}

	entry := requireSingleRunlogEntry(t, logDir)
	if entry.ExitCode != realSignalKilledExit {
		t.Fatalf("runlog 记录 exit_code=%d，期望 %d（失败必须如实落盘）：%+v", entry.ExitCode, realSignalKilledExit, entry)
	}
	if entry.TimedOut {
		t.Fatalf("runlog 把信号死亡记成超时：%+v", entry)
	}
	if entry.Mode != "scheduled" {
		t.Fatalf("runlog mode=%q，期望 scheduled：%+v", entry.Mode, entry)
	}
	if entry.TaskName != "real-kill-wrapper" {
		t.Fatalf("runlog task_name=%q，期望 real-kill-wrapper：%+v", entry.TaskName, entry)
	}
	requireProcessReaped(t, pid)

	t.Logf("真实 SIGKILL 证据（定时路径）：生产 RunTaskMode 拉起真实子进程 pid=%d 并 kill -9；"+
		"包装命令退出码=%d；runlog 记录 exit_code=%d mode=scheduled timed_out=false；kill(pid,0)=ESRCH",
		pid, outcome.code, entry.ExitCode)
}
