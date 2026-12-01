//go:build linux

// 真实超时用例（task-162）：真实慢命令被生产超时路径终止并回收。
//
// 两条生产路径、两种预算来源：
//  1. 手动执行（store.Run → executeEntry）：预算是调用方 context 截止——生产
//     dispatch 层正是用 context.WithTimeout(65s) 包住 cron.run 后传入；本用例用
//     调用方 100ms 预算驱动同一条生产终止路径（CommandContext → 进程组 SIGKILL →
//     WaitDelay 回收）。替身 exec sleep 5，远长于预算。断言：RunResult.TimedOut=true、
//     ExitCode=-1（进程组被信号终止，生产对信号死亡的事实上报）、耗时 ≈ 预算、
//     runlog 记录 timed_out=true、替身被 Wait 回收。
//  2. 定时执行（`<bin> __task-run ...`，即系统 cron 到点执行的生产命令）：预算是
//     生产硬超时 taskRunTimeout（1 小时常量，与 cron 生态的 1 小时兜底口径一致），
//     直接等 1 小时不可行；本用例用 `go build -overlay` 只在**测试构建**里把该常量
//     覆盖为 1s，仓库文件不动、断言不放宽。断言：进程退出码 124、runlog 记录
//     exit_code=124 / timed_out=true、耗时 ≥1s 且远小于 sleep 5 自然退出。
//
// 门控：默认 `go test` 打印 skip 原因后跳过；真实注入由
// `KORE_REAL_FAULT=1 go test -count=1 ./tests/fault/...` 单独验收。
package fault

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/pengtang1024/kore-plugin-cron/internal/croncore"
)

const (
	// realTimeoutBudget 是手动路径用例的调用方预算（生产 dispatch 以同一机制传入预算）。
	realTimeoutBudget = 100 * time.Millisecond

	// realTimeoutWrapperBudget 是 -overlay 覆盖后的生产定时路径预算（整秒，1s）。
	realTimeoutWrapperBudget = time.Second

	// realTimeoutElapsedLimit 是「预算已生效」的耗时上界（预算 + 进程启动/回收余量，
	// 远小于替身 sleep 5 自然退出）。
	realTimeoutElapsedLimit = 4 * time.Second
)

// TestRealTimeoutSlowCommandManualRun 真实超时（手动路径）：真实慢命令 exec sleep 5，
// 调用方 100ms 预算到点后生产 executeEntry 终止进程组并回收，结果如实带 timed_out。
func TestRealTimeoutSlowCommandManualRun(t *testing.T) {
	requireRealFault(t)
	requireBin(t, "sleep", "复现命令 `sh -c 'printf \"%s\\n\" \"$$\" > runner.pid; exec sleep 5'` + 100ms 调用方预算")

	root := t.TempDir()
	scriptDir := t.TempDir()
	standin := writeExecutable(t, filepath.Join(scriptDir, "real-timeout-standin.sh"), realKillStandin("等待生产预算到点"))
	cronFile := filepath.Join(root, "crontab")
	realKillFixtureCrontab(t, cronFile, standin, "real-timeout-fixture")
	isolateStateEnv(t, root, cronFile)

	store := croncore.NewStore()
	started := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), realTimeoutBudget)
	defer cancel()
	out := callRunAsync(store, croncore.RunParams{Index: intPtr(0)}, ctx)
	pid := waitPIDFile(t, filepath.Join(scriptDir, "runner.pid"))
	outcome := awaitRun(t, out)
	elapsed := time.Since(started)

	if outcome.err != nil {
		t.Fatalf("超时路径应放进 RunResult 展示而不是抛 error：%v", outcome.err)
	}
	result := outcome.result
	if result == nil {
		t.Fatal("store.Run 返回 nil 结果")
	}
	if !result.TimedOut {
		t.Fatalf("超时未标记（TimedOut=false），真实慢命令可能等到了自然退出：%+v", result)
	}
	if result.ExitCode != -1 {
		t.Fatalf("ExitCode = %d，期望 -1（进程组被信号终止的生产事实）：%+v", result.ExitCode, result)
	}
	if elapsed < realTimeoutBudget {
		t.Fatalf("调用耗时 %s 短于预算 %s：超时不是预算到点触发的", elapsed, realTimeoutBudget)
	}
	if elapsed >= realTimeoutElapsedLimit {
		t.Fatalf("调用耗时 %s ≥ %s：真实子进程未被预算终止（可能等到了 sleep 5 自然退出）",
			elapsed, realTimeoutElapsedLimit)
	}
	entry := requireSingleRunlogEntry(t, filepath.Join(root, "runlog"))
	if !entry.TimedOut {
		t.Fatalf("runlog 未记录 timed_out=true：%+v", entry)
	}
	if entry.ExitCode != -1 {
		t.Fatalf("runlog 记录 exit_code=%d，期望 -1：%+v", entry.ExitCode, entry)
	}
	if entry.Mode != "manual" {
		t.Fatalf("runlog mode=%q，期望 manual：%+v", entry.Mode, entry)
	}
	requireProcessReaped(t, pid)

	t.Logf("真实超时证据（手动路径）：生产 executeEntry 拉起真实子进程 pid=%d（exec sleep 5），"+
		"调用方预算 %s 到点后由生产 CommandContext 终止进程组并回收；store.Run 返回 timed_out=true / "+
		"exit_code=-1；耗时 %s（< %s）；runlog 记录 timed_out=true；kill(pid,0)=ESRCH",
		pid, realTimeoutBudget, elapsed.Round(time.Millisecond), realTimeoutElapsedLimit)
}

// TestRealTimeoutWrapperProductionBudget 真实超时（定时路径）：-overlay 把生产
// taskRunTimeout 常量在测试构建里覆盖为 1s，真实构建的二进制以生产包装模式执行
// exec sleep 5 的替身 → 1s 预算到点终止进程组，退出码 124 + runlog 如实落盘。
func TestRealTimeoutWrapperProductionBudget(t *testing.T) {
	requireRealFault(t)
	_ = requireBin(t, "sleep", "复现命令 `sh -c 'printf \"%s\\n\" \"$$\" > runner.pid; exec sleep 5'` + 1s 生产最小预算（-overlay 覆盖 taskRunTimeout）")

	scriptDir := t.TempDir()
	standin := writeExecutable(t, filepath.Join(scriptDir, "real-timeout-standin.sh"), realKillStandin("等待生产预算到点"))
	logDir := t.TempDir()
	logPath := filepath.Join(logDir, realRunlogFileName)

	overlayPath := withPatchedTaskRunTimeout(t, realTimeoutWrapperBudget)
	binary := buildCronBinary(t, overlayPath)

	started := time.Now()
	cmd := exec.Command(binary, "__task-run", logPath, "real-timeout-wrapper", standin)
	output, runErr := cmd.CombinedOutput()
	elapsed := time.Since(started)

	exitCode := 0
	if runErr != nil {
		var exitErr *exec.ExitError
		if !errors.As(runErr, &exitErr) {
			t.Fatalf("包装命令执行失败：%v\n%s", runErr, output)
		}
		exitCode = exitErr.ExitCode()
	}
	const wantExit = 124
	if exitCode != wantExit {
		t.Fatalf("包装命令退出码 = %d，期望 %d（生产超时口径 124）：\n%s", exitCode, wantExit, output)
	}
	if elapsed < realTimeoutWrapperBudget {
		t.Fatalf("调用耗时 %s 短于生产最小预算 %s：超时不是预算到点触发的", elapsed, realTimeoutWrapperBudget)
	}
	if elapsed >= realTimeoutElapsedLimit {
		t.Fatalf("调用耗时 %s ≥ %s：真实子进程未被预算终止（可能等到了 sleep 5 自然退出）",
			elapsed, realTimeoutElapsedLimit)
	}
	entry := requireSingleRunlogEntry(t, logDir)
	if !entry.TimedOut {
		t.Fatalf("runlog 未记录 timed_out=true：%+v", entry)
	}
	if entry.ExitCode != wantExit {
		t.Fatalf("runlog 记录 exit_code=%d，期望 %d：%+v", entry.ExitCode, wantExit, entry)
	}
	if entry.Mode != "scheduled" {
		t.Fatalf("runlog mode=%q，期望 scheduled：%+v", entry.Mode, entry)
	}
	if entry.TaskName != "real-timeout-wrapper" {
		t.Fatalf("runlog task_name=%q，期望 real-timeout-wrapper：%+v", entry.TaskName, entry)
	}

	t.Logf("真实超时证据（定时路径）：-overlay 测试构建把生产 taskRunTimeout 覆盖为 %s（仓库文件零改动）；"+
		"真实构建二进制以生产包装模式拉起真实子进程（exec sleep 5），预算到点后生产 CommandContext 终止进程组；"+
		"退出码 %d；runlog 记录 exit_code=%d timed_out=true mode=scheduled；耗时 %s（≥ %s 且 < %s）",
		realTimeoutWrapperBudget, wantExit, entry.ExitCode, elapsed.Round(time.Millisecond),
		realTimeoutWrapperBudget, realTimeoutElapsedLimit)
}
