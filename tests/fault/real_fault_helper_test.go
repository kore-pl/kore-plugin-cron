//go:build linux

// 真实故障套件（task-162）的公共夹具：环境门控、skip 原文打印、真实方法调用与回收断言。
//
// 四类真实注入——真实子进程 SIGKILL、真实内核 ENOSPC（tmpfs 写满）、真实 cgroup OOM
// （systemd 瞬时 scope MemoryMax=32M）、真实慢命令超时（生产 context 预算与
// -overlay 覆盖的 taskRunTimeout=1s 生产常量）——全部由 KORE_REAL_FAULT=1 门控：
// 未开启时 `go test ./tests/fault/...` 只跑进程内合成用例，真实用例打印 skip 原因
// （含可复现命令）后跳过。skip 不是通过；真实注入由
// `KORE_REAL_FAULT=1 go test -count=1 ./tests/fault/...` 单独验收。
//
// 隔离口径（G-29 运行态写边界）：真实用例一律经 KORE_CRON_FILE /
// KORE_CRON_RUNLOG_DIR 把落盘面指向 t.TempDir()，绝不触碰本机真实用户 crontab。
package fault

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/pengtang1024/kore-plugin-cron/internal/croncore"
)

const (
	// realFaultGate 是真实故障套件的环境门控：只有值为 "1" 时才真正注入。
	realFaultGate = "KORE_REAL_FAULT"

	// realCallBudget 是注入故障后等待方法收敛的上限：故障方法必须返回，不能挂住。
	realCallBudget = 30 * time.Second

	// realRunnerReadyTimeout 是等待替身把自身 PID 写入文件的上限。
	realRunnerReadyTimeout = 10 * time.Second

	// realRunlogFileName 是逐任务执行日志文件名，与 croncore 内部常量同值；
	// wrapper 的 runlog 路径校验要求它必须是目录下的文件名。
	realRunlogFileName = "runlog.jsonl"

	// realSignalKilledExit 是 shell 对「子进程被 SIGKILL 终止」的上报退出码（128+9）。
	// 本机 /bin/sh 是 dash：`sh -c <脚本>` 不做 exec 优化，替身是 sh 的子进程，
	// 替身被信号杀死后 sh 以 137 正常退出——这是生产 executeEntry 能拿到的事实。
	realSignalKilledExit = 137

	// realTimeoutSleep 是替身自然退出的时长；真实超时必须远早于它发生。
	realTimeoutSleep = 5 * time.Second
)

// requireRealFault 检查门控；未开启时 skip 并打印原因。
// 原因用 fmt.Printf 主动打印：不加 -v 的 `go test` 不显示 Skip 消息，门控跳过必须在
// 默认输出里可见——否则「静默跳过」和「真的通过」在日志上无法区分。
func requireRealFault(t *testing.T) {
	t.Helper()
	if os.Getenv(realFaultGate) == "1" {
		return
	}
	reason := fmt.Sprintf(
		"环境门控未开启：只有 %s=1 才运行真实故障用例；当前 %s=%q（默认 go test 不碰真实子进程与超时预算/内核 ENOSPC/cgroup OOM）",
		realFaultGate, realFaultGate, os.Getenv(realFaultGate))
	fmt.Printf("[SKIP] %s: %s\n", t.Name(), reason)
	t.Skip(reason)
}

// skipRealFault 打印 skip 原因（含复现命令与原始输出）并跳过当前用例。
func skipRealFault(t *testing.T, reason string) {
	t.Helper()
	fmt.Printf("[SKIP] %s: %s\n", t.Name(), reason)
	t.Skip(reason)
}

// requireBin 返回 PATH 中的可执行文件绝对路径；缺失时 skip 并打印复现命令。
func requireBin(t *testing.T, name, hint string) string {
	t.Helper()
	path, err := exec.LookPath(name)
	if err != nil {
		skipRealFault(t, fmt.Sprintf("不可用环境：PATH 中无 %s（%v）；%s", name, err, hint))
	}
	return path
}

// writeExecutable 写一个 0755 的可执行脚本文件，返回其绝对路径。
func writeExecutable(t *testing.T, path, body string) string {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatalf("写入可执行替身脚本 %s 失败：%v", path, err)
	}
	return path
}

// realKillStandin 是 SIGKILL 用例的计划命令替身：先把「已启动」写到 stderr
// （生产 executeEntry 会把 stderr 收进 RunResult.Output），再登记自身 PID，最后
// exec sleep 等待外部 kill -9 / 生产预算。PID 文件写在脚本同目录。
func realKillStandin(waitNote string) string {
	return `#!/bin/sh
echo "替身任务命令已启动，` + waitNote + `" >&2
printf '%s\n' "$$" > "$(dirname "$0")/runner.pid"
exec sleep ` + itoaReal(int64(realTimeoutSleep/time.Second)) + `
`
}

// itoaReal 是套件内的极小整数转格式化（避免与包内其它名字冲突）。
func itoaReal(seconds int64) string { return fmt.Sprintf("%d", seconds) }

// realKillFixtureCrontab 写一份隔离 crontab 文件：注释行给出 runlog 的 task_name，
// 任务行是普通 shell 任务（不套 wrapper），schedule 不会到点，命令是替身脚本。
func realKillFixtureCrontab(t *testing.T, path, standin, name string) {
	t.Helper()
	content := "# " + name + "\n30 3 * * * " + standin + "\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("写入隔离 crontab %s 失败：%v", path, err)
	}
}

// isolateStateEnv 把落盘面全部指到本用例的临时目录：KORE_CRON_FILE（crontab 文件）、
// KORE_STATE_DIR（备份目录根）、KORE_CRON_RUNLOG_DIR（逐任务执行日志目录）、
// KORE_CRON_BACKUP_DIR（备份目录显式钉住，避免继承宿主环境同名变量）。
func isolateStateEnv(t *testing.T, root, cronFile string) {
	t.Helper()
	t.Setenv("KORE_CRON_FILE", cronFile)
	t.Setenv("KORE_STATE_DIR", root)
	t.Setenv("KORE_CRON_BACKUP_DIR", filepath.Join(root, "cron-backup"))
	t.Setenv("KORE_CRON_RUNLOG_DIR", filepath.Join(root, "runlog"))
}

// runOutcome 是一次 store.Run 的返回：结果与错误二选一。
type runOutcome struct {
	result *croncore.RunResult
	err    error
}

// callRunAsync 在 goroutine 里跑一次 store.Run（生产 executeEntry 路径）。
// 调用方负责先等替身登记 PID、注入故障，再收结果。
func callRunAsync(store *croncore.Store, params croncore.RunParams, ctx context.Context) <-chan runOutcome {
	out := make(chan runOutcome, 1)
	go func() {
		result, err := store.Run(ctx, params)
		out <- runOutcome{result: result, err: err}
	}()
	return out
}

// awaitRun 在预算内收结果；超时即失败（真实故障注入后方法必须收敛）。
func awaitRun(t *testing.T, out <-chan runOutcome) runOutcome {
	t.Helper()
	select {
	case outcome := <-out:
		return outcome
	case <-time.After(realCallBudget):
		t.Fatalf("真实故障注入后 store.Run 在 %s 内未返回（挂住）", realCallBudget)
		return runOutcome{}
	}
}

// taskRunOutcome 是一次 croncore.RunTaskMode 的返回。
type taskRunOutcome struct {
	code    int
	handled bool
	stdout  string
	stderr  string
}

// callTaskRunAsync 在 goroutine 里跑一次生产包装执行（croncore.RunTaskMode）。
func callTaskRunAsync(args []string) <-chan taskRunOutcome {
	out := make(chan taskRunOutcome, 1)
	go func() {
		var stdout, stderr strings.Builder
		code, handled := croncore.RunTaskMode(args, &stdout, &stderr)
		out <- taskRunOutcome{code: code, handled: handled, stdout: stdout.String(), stderr: stderr.String()}
	}()
	return out
}

// awaitTaskRun 在预算内收结果；超时即失败。
func awaitTaskRun(t *testing.T, out <-chan taskRunOutcome) taskRunOutcome {
	t.Helper()
	select {
	case outcome := <-out:
		return outcome
	case <-time.After(realCallBudget):
		t.Fatalf("真实故障注入后 RunTaskMode 在 %s 内未返回（挂住）", realCallBudget)
		return taskRunOutcome{}
	}
}

// waitPIDFile 等待替身进程把自身 PID 写进文件（真实子进程已 exec 起来的证据）。
// PID 文件是替身死前写好的普通文件，进程死亡不影响读取。
func waitPIDFile(t *testing.T, path string) int {
	t.Helper()
	pid, err := readPIDFile(path, realRunnerReadyTimeout)
	if err != nil {
		t.Fatalf("等待替身登记 PID 失败：%v", err)
	}
	return pid
}

// readPIDFile 轮询读取 PID 文件，直到超时。
func readPIDFile(path string, timeout time.Duration) (int, error) {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for {
		data, err := os.ReadFile(path)
		if err == nil {
			var pid int
			if _, scanErr := fmt.Sscanf(strings.TrimSpace(string(data)), "%d", &pid); scanErr == nil && pid > 0 {
				return pid, nil
			}
			lastErr = fmt.Errorf("PID 文件内容非法：%q", string(data))
		} else {
			lastErr = err
		}
		if time.Now().After(deadline) {
			return 0, fmt.Errorf("等待 %s 超时（%s）：%v", path, timeout, lastErr)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// requirePIDAlive 断言真实子进程在注入前还活着（PID 文件不是陈旧值）。
func requirePIDAlive(t *testing.T, pid int) {
	t.Helper()
	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatalf("真实子进程 pid=%d 在注入前已不存在（%v），pid 文件可能是陈旧值", pid, err)
	}
}

// requireProcessReaped 断言进程已被生产执行路径的 Wait 回收：kill(pid, 0) 必须是 ESRCH。
func requireProcessReaped(t *testing.T, pid int) {
	t.Helper()
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("真实子进程 pid=%d 未被回收（kill(pid,0)=%v，期望 ESRCH）", pid, err)
	}
}

// runlogEntryAt 读取隔离 runlog 文件的全部记录；want 指定期望条数。
func readRunlogEntries(t *testing.T, path string) []croncore.RunlogEntry {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取 runlog %s 失败（执行记录没有落盘）：%v", path, err)
	}
	entries := make([]croncore.RunlogEntry, 0, 4)
	for _, raw := range strings.Split(string(data), "\n") {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		var entry croncore.RunlogEntry
		if err := json.Unmarshal([]byte(raw), &entry); err != nil {
			t.Fatalf("runlog 存在无法解析的半截行（无半写契约被破坏）：%q（err=%v）", raw, err)
		}
		entries = append(entries, entry)
	}
	return entries
}

// requireSingleRunlogEntry 断言隔离 runlog 恰好有一条记录并返回它。
func requireSingleRunlogEntry(t *testing.T, logDir string) croncore.RunlogEntry {
	t.Helper()
	entries := readRunlogEntries(t, filepath.Join(logDir, realRunlogFileName))
	if len(entries) != 1 {
		t.Fatalf("runlog 记录数 = %d，期望 1（本次执行的唯一记录）：%+v", len(entries), entries)
	}
	return entries[0]
}

// buildCronBinary 用 `go build` 构建插件二进制（可选 -overlay 覆盖源文件），
// 返回二进制绝对路径。测试构建继承 GOCACHE/GOTMPDIR，并强制 GOWORK=off，
// 与验收命令口径一致；不触碰仓库文件。
func buildCronBinary(t *testing.T, overlayPath string) string {
	t.Helper()
	goBin := requireBin(t, "go", "复现命令 `GOWORK=off go build -o /tmp/kore-plugin-cron .`")
	repoRoot := repoRootDir(t)
	output := filepath.Join(t.TempDir(), "kore-plugin-cron")
	args := []string{"build"}
	if overlayPath != "" {
		args = append(args, "-overlay="+overlayPath)
	}
	args = append(args, "-o", output, ".")
	cmd := exec.Command(goBin, args...)
	cmd.Dir = repoRoot
	cmd.Env = append(os.Environ(), "GOWORK=off")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("构建插件二进制失败：%v\n%s", err, out)
	}
	return output
}

// repoRootDir 返回本仓根目录（<repo>/tests/fault → <repo>）。
func repoRootDir(t *testing.T) string {
	t.Helper()
	packageDir, err := os.Getwd()
	if err != nil {
		t.Fatalf("读取测试工作目录失败：%v", err)
	}
	return filepath.Dir(filepath.Dir(packageDir))
}

// withPatchedTaskRunTimeout 把生产源文件里的 taskRunTimeout 常量替换成给定预算，
// 返回 overlay JSON 路径与补丁后的源文件路径（都放在临时目录，仓库文件不动）。
// 匹配不到或匹配多处都直接失败，避免生产常量变化后用例悄悄失去约束。
func withPatchedTaskRunTimeout(t *testing.T, budget time.Duration) (overlayPath string) {
	t.Helper()
	sourcePath := filepath.Join(repoRootDir(t), "internal", "croncore", "runlog.go")
	source, err := os.ReadFile(sourcePath)
	if err != nil {
		t.Fatalf("读取生产超时源文件 %s 失败：%v", sourcePath, err)
	}
	line := regexp.MustCompile(`(?m)^([ \t]*taskRunTimeout = )[^\n]+$`)
	matches := line.FindAllSubmatchIndex(source, -1)
	if len(matches) != 1 {
		t.Fatalf("生产超时常量 taskRunTimeout 命中 %d 处，期望 1 处"+
			"（internal/croncore/runlog.go 的常量形状变化时需同步更新本用例）", len(matches))
	}
	replacement := []byte(fmt.Sprintf("${1}time.Duration(%d)", int64(budget)))
	patched := line.ReplaceAll(source, replacement)
	workDir := t.TempDir()
	patchedPath := filepath.Join(workDir, "runlog.go")
	if err := os.WriteFile(patchedPath, patched, 0o644); err != nil {
		t.Fatalf("写入最小预算源文件失败：%v", err)
	}
	overlayJSON, err := json.Marshal(map[string]map[string]string{
		"Replace": {sourcePath: patchedPath},
	})
	if err != nil {
		t.Fatalf("编码 -overlay 配置失败：%v", err)
	}
	overlayPath = filepath.Join(workDir, "overlay.json")
	if err := os.WriteFile(overlayPath, overlayJSON, 0o644); err != nil {
		t.Fatalf("写入 -overlay 配置失败：%v", err)
	}
	return overlayPath
}

// readEvidence 把证据文件读出并解析成 map（缺失键由调用方断言报错）。
func readEvidence(t *testing.T, path string) map[string]string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取证据文件 %s 失败：%v", path, err)
	}
	return parseEvidence(string(data))
}

// waitEvidenceField 等待证据文件里出现 key= 行并返回其值。
// scope 启动需要时间：文件尚不存在按「还没写出来」处理，超时才硬失败。
func waitEvidenceField(t *testing.T, path, key string, timeout time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var lastErr error
	for {
		if data, err := os.ReadFile(path); err == nil {
			fields := parseEvidence(string(data))
			if value, ok := fields[key]; ok {
				return value
			}
			lastErr = fmt.Errorf("证据文件尚无 %s= 行（现有键：%v）", key, evidenceKeys(fields))
		} else if os.IsNotExist(err) {
			lastErr = fmt.Errorf("证据文件尚未写出：%v", err)
		} else {
			t.Fatalf("读取证据文件 %s 失败：%v", path, err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("等待证据 %s 超时（%s）：%v", key, timeout, lastErr)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// parseEvidence 把 "k=v" 行解析成 map（等待与严格读取共用）。
func parseEvidence(text string) map[string]string {
	fields := make(map[string]string)
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if key, value, ok := strings.Cut(line, "="); ok && key != "" {
			fields[key] = value
		}
	}
	return fields
}

// evidenceKeys 列出证据键（用于失败信息）。
func evidenceKeys(fields map[string]string) []string {
	keys := make([]string, 0, len(fields))
	for key := range fields {
		keys = append(keys, key)
	}
	return keys
}

// lastLine 取多行输出的最后一条非空行（错误里带原文，不刷屏）。
func lastLine(text string) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if line := strings.TrimSpace(lines[i]); line != "" {
			return line
		}
	}
	return ""
}
