//go:build linux

// 真实 ENOSPC 用例（task-162）：状态与执行日志的落盘面被写满 → 真实内核 ENOSPC。
//
// 挂 64 KiB tmpfs 需要 CAP_SYS_ADMIN，因此父用例用 `unshare -rm` 复跑本测试二进制、
// 只执行子用例；父进程只做环境探测与结论转述，子进程里的断言全是硬失败（不 skip），
// 避免「子进程 skip、父进程 exit 0」的假通过。
//
// 为什么不用 /dev/full：本插件 Add 先 read 再 write，KORE_CRON_FILE=/dev/full 会在
// 读取阶段无限读零（os.ReadFile 永不 EOF），且原子写的临时文件必须落在目标目录——
// 与 tests/boundary/resource_test.go 同一结论；因此用 tmpfs 配额制造真实 ENOSPC。
//
// 子用例断言（生产路径，两处落盘面各一）：
//  1. 控制组：statfs 容量 ≤128 KiB 且对满载文件系统的新建小文件写入必得 ENOSPC
//     （证明限额真实生效，不是目录权限之类的旁路）；
//  2. cron.add：saveBackup 先在满载 tmpfs 上建备份文件 → ErrIO + errno 原文
//     "no space left on device"；crontab 内容一个字节不变，备份目录零半成品；
//  3. cron.run：任务命令本身成功（ExitCode=0，生产契约「日志失败不改变任务结果」），
//     但 runlog 追加失败必须以 RunResult.LogError 如实上报（含 errno 原文），
//     且 runlog 文件零半截行——无半写。
//
// 门控：默认 `go test` 打印 skip 原因后跳过；真实注入由
// `KORE_REAL_FAULT=1 go test -count=1 ./tests/fault/...` 单独验收。
package fault

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/pengtang1024/kore-plugin-cron/internal/croncore"
)

const (
	// realENOSPCChildEnv 把「已在 user+mount 命名空间内」传达给复用的测试二进制：
	// 值为挂了 64 KiB tmpfs 的状态目录。
	realENOSPCChildEnv = "KORE_REAL_CRON_ENOSPC_DIR"

	// realENOSPCChildCase 是子用例过滤表达式：父进程复跑同一二进制时只跑它。
	realENOSPCChildCase = "^TestRealENOSPCStateWriteNoHalfWrite$"

	// realENOSPCTmpfsSize 是 tmpfs 容量：放得下目录项与启动期写入，
	// 远小于一次填充写入。
	realENOSPCTmpfsSize = "64k"

	// realENOSPCFloodBytes 是控制组探测的字节数（512 KiB ≫ 64 KiB 限额）。
	realENOSPCFloodBytes = 512 << 10
)

// TestRealENOSPCStateWriteNoHalfWrite 真实 ENOSPC：64 KiB tmpfs 被真实写满后，
// 生产 crontab 备份/写入与 runlog 追加撞上内核 ENOSPC → errno 可读 + 无半写。
func TestRealENOSPCStateWriteNoHalfWrite(t *testing.T) {
	requireRealFault(t)
	if stateDir := os.Getenv(realENOSPCChildEnv); stateDir != "" {
		requireENOSPCStateWrites(t, stateDir)
		return
	}

	unshare := requireBin(t, "unshare", "复现命令 `unshare -rm sh -c 'mount -t tmpfs -o size=64k tmpfs <dir> && dd if=/dev/zero of=<dir>/x bs=1024 count=512'`")
	sh := requireBin(t, "sh", "复现命令 `dd if=/dev/zero of=/dev/full bs=1024 count=1`")
	binary, err := os.Executable()
	if err != nil {
		t.Fatalf("定位测试二进制失败：%v", err)
	}
	dir := t.TempDir()

	// 环境探测：同一命名空间里挂 64 KiB tmpfs 并写 512 KiB，必须拿到内核 ENOSPC。
	// 不具备 user namespace / tmpfs 限额的宿主在这里 skip，并打印可复现命令与原文。
	probe := `mount -t tmpfs -o size=` + realENOSPCTmpfsSize + ` tmpfs "$1" || exit 97
dd if=/dev/zero of="$1/probe.bin" bs=1024 count=512 2>/dev/null
if echo x > "$1/probe.txt" 2>/dev/null; then rm -f "$1/probe.txt"; echo PROBE-NOT-FULL; exit 99; fi
echo PROBE-ENOSPC-OK`
	probeOut, probeErr := exec.Command(unshare, "-rm", sh, "-c", probe, "sh", dir).CombinedOutput()
	// 本仓探测脚本的口径：tmpfs 挂载 + 写满 + 控制组写入被内核拒绝后打印
	// PROBE-ENOSPC-OK 并 exit 0；任何其它退出或缺少标记都是环境不可用。
	if probeErr != nil || !strings.Contains(string(probeOut), "PROBE-ENOSPC-OK") {
		skipRealFault(t, "不可用环境：user+mount 命名空间或 tmpfs 限额不可用（退出："+
			errText(probeErr)+"；原文："+lastLine(string(probeOut))+"）；复现命令 `unshare -rm sh -c 'mount -t tmpfs -o size=64k tmpfs <dir> && dd if=/dev/zero of=<dir>/x bs=1024 count=512'`")
	}

	// 子用例：同一二进制在新命名空间内只跑本用例，断言落在生产落盘路径上。
	child := `mount -t tmpfs -o size=` + realENOSPCTmpfsSize + ` tmpfs "$1" || exit 97
exec "$2" -test.run="$3" -test.v -test.timeout=120s`
	cmd := exec.Command(unshare, "-rm", sh, "-c", child, "sh", dir, binary, realENOSPCChildCase)
	cmd.Env = append(os.Environ(), realFaultGate+"=1", realENOSPCChildEnv+"="+dir)
	childOut, childErr := cmd.CombinedOutput()
	if childErr != nil {
		t.Fatalf("真实 ENOSPC 子用例失败（退出 %v）：\n%s", childErr, childOut)
	}
	// 退出码 0 不足以证明实跑：必须命中子用例且没被 skip（-run 未命中也是 exit 0）。
	if strings.Contains(string(childOut), "--- SKIP") ||
		!strings.Contains(string(childOut), "--- PASS: "+strings.Trim(realENOSPCChildCase, "^$")) ||
		!strings.Contains(string(childOut), "真实 ENOSPC 证据") {
		t.Fatalf("子用例退出 0 但没有真实 ENOSPC 证据标记（skip 不等于通过）：\n%s", childOut)
	}
	for _, line := range strings.Split(string(childOut), "\n") {
		if strings.Contains(line, "真实 ENOSPC 证据") {
			t.Logf("子用例证据：%s", strings.TrimSpace(line))
		}
	}
	t.Logf("真实 ENOSPC 父进程核对：子用例在 unshare -rm 命名空间内 exit 0 且带证据标记；末行：%s",
		lastLine(string(childOut)))
}

// requireENOSPCStateWrites 是命名空间内的子用例：在已挂 64 KiB tmpfs 的状态目录上
// 走生产 cron.add 与 cron.run 的真实落盘路径，断言内核 ENOSPC 被读成可读错误且无半写。
func requireENOSPCStateWrites(t *testing.T, stateDir string) {
	t.Helper()

	// 证据 0：目录容量确实是 64 KiB（tmpfs 限额已生效，不是普通目录）。
	var stat syscall.Statfs_t
	if err := syscall.Statfs(stateDir, &stat); err != nil {
		t.Fatalf("statfs %s 失败：%v", stateDir, err)
	}
	totalBytes := stat.Blocks * uint64(stat.Bsize)
	if totalBytes == 0 || totalBytes > 128<<10 {
		t.Fatalf("状态目录容量 = %d 字节，期望 ≤128 KiB 的 tmpfs 限额（限额未生效）", totalBytes)
	}

	// 生产落盘面的初始形态：crontab（含一条任务）、备份目录、runlog 文件都先建好，
	// 让失败打在「生产真正写数据」的路径上，而不是打在 mkdir 上。
	cronFile := filepath.Join(stateDir, "crontab")
	backupDir := filepath.Join(stateDir, "cron-backup")
	runlogDir := filepath.Join(stateDir, "runlog")
	fixture := "30 3 * * * /bin/echo cron-enospc-fixture\n"
	for _, step := range []struct {
		name string
		run  func() error
	}{
		{"写隔离 crontab", func() error { return os.WriteFile(cronFile, []byte(fixture), 0o600) }},
		{"创建备份目录", func() error { return os.MkdirAll(backupDir, 0o700) }},
		{"创建 runlog 目录", func() error { return os.MkdirAll(runlogDir, 0o700) }},
		{"预建空 runlog 文件", func() error {
			file, err := os.OpenFile(filepath.Join(runlogDir, realRunlogFileName),
				os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
			if err != nil {
				return err
			}
			return file.Close()
		}},
	} {
		if err := step.run(); err != nil {
			t.Fatalf("%s 失败：%v", step.name, err)
		}
	}

	// 把 tmpfs 写满：追加 4 KiB 块直到内核拒绝，再用「新建小文件必得 ENOSPC」做控制组。
	fillUntilFull(t, stateDir)
	probePath := filepath.Join(stateDir, "kernel-probe.txt")
	probeErr := os.WriteFile(probePath, []byte("probe"), 0o600)
	_ = os.Remove(probePath)
	if !errors.Is(probeErr, syscall.ENOSPC) {
		t.Fatalf("控制组：满载 tmpfs 上的新建文件写入未返回 ENOSPC，而是 %v", probeErr)
	}

	// 落盘面 1：cron.add 的备份写。生产 saveBackup 先建备份文件 → 内核 ENOSPC。
	store := croncore.NewStore()
	isolateStateEnv(t, stateDir, cronFile)
	addCtx, addCancel := tctx(realCallBudget)
	defer addCancel()
	_, addErr := store.Add(addCtx, croncore.AddParams{
		Schedule: "0 4 * * *", Command: "/bin/true", Comment: "real-enospc",
	})
	if !errors.Is(addErr, croncore.ErrIO) {
		t.Fatalf("真实 ENOSPC 必须映射为 ErrIO，实际 %v", addErr)
	}
	if addErr == nil || !strings.Contains(addErr.Error(), "no space left on device") {
		t.Fatalf("错误信息未含内核 ENOSPC 原文（应至少出现 no space left on device）：%v", addErr)
	}
	if got := readCrontabString(t, cronFile); got != fixture {
		t.Fatalf("写失败不得半写 crontab：期望 %q 实际 %q", fixture, got)
	}
	if backups := dirEntryNames(t, backupDir); len(backups) != 0 {
		t.Fatalf("备份写失败后目录不得残留半成品：%v", backups)
	}

	// 落盘面 2：cron.run 的执行日志追加。任务命令本身成功（生产契约：日志失败
	// 不改变任务结果），但失败必须以 LogError 如实上报，runlog 零半截行。
	runlogPath := filepath.Join(runlogDir, realRunlogFileName)
	runCtx, runCancel := tctx(realCallBudget)
	defer runCancel()
	outcome := awaitRun(t, callRunAsync(store, croncore.RunParams{Index: intPtr(0)}, runCtx))
	if outcome.err != nil {
		t.Fatalf("任务命令成功时 store.Run 不应报错：%v", outcome.err)
	}
	if outcome.result == nil || outcome.result.ExitCode != 0 {
		t.Fatalf("任务命令应成功执行（ExitCode=0），实际 %+v", outcome.result)
	}
	if outcome.result.LogError == "" ||
		!strings.Contains(strings.ToLower(outcome.result.LogError), "no space left on device") {
		t.Fatalf("runlog 写满失败必须以 LogError 上报 errno 原文，实际 LogError=%q", outcome.result.LogError)
	}
	if info, err := os.Stat(runlogPath); err != nil || info.Size() != 0 {
		t.Fatalf("runlog 追加失败后不得留下半截行：stat=%v err=%v", info, err)
	}

	t.Logf("真实 ENOSPC 证据：tmpfs 容量 %d 字节；控制组新建文件写入 → ENOSPC；"+
		"cron.add 返回 ErrIO（%v）；crontab 零半写、备份目录零残留；"+
		"cron.run 任务成功但 runlog 追加失败以 LogError 上报（%q）、runlog 零半截行",
		totalBytes, addErr, outcome.result.LogError)
}

// fillUntilFull 向 tmpfs 追加 4 KiB 块直到内核拒绝写入；上限 64 次（64 KiB / 4 KiB
// 的 8 倍余量），超限说明限额未生效，按硬失败处理。
func fillUntilFull(t *testing.T, dir string) {
	t.Helper()
	filler := filepath.Join(dir, "filler.bin")
	for attempt := 0; attempt < 64; attempt++ {
		file, err := os.OpenFile(filler, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
		if err != nil {
			if errors.Is(err, syscall.ENOSPC) {
				return // 连新建/打开都被拒绝：文件系统已满
			}
			t.Fatalf("打开填充文件失败：%v", err)
		}
		_, writeErr := file.Write(make([]byte, 4096))
		_ = file.Close()
		if writeErr != nil {
			if errors.Is(writeErr, syscall.ENOSPC) {
				return
			}
			t.Fatalf("填充 tmpfs 失败：%v", writeErr)
		}
	}
	t.Fatalf("追加 64 次 4 KiB 后 tmpfs 仍未写满（限额未生效）")
}

// readCrontabString 读取隔离 crontab 的当前内容。
func readCrontabString(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取隔离 crontab %s 失败：%v", path, err)
	}
	return string(data)
}

// dirEntryNames 列出目录下的条目名。
func dirEntryNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("读取目录 %s 失败：%v", dir, err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

// errText 把 error 压成一行，nil 时返回 "nil"（skip 证据不丢）。
func errText(err error) string {
	if err == nil {
		return "nil"
	}
	return strings.Join(strings.Fields(err.Error()), " ")
}

// tctx 返回一个带兜底预算的 context：ENOSPC 用例不需要外部取消，
// 预算只防方法挂住（不改变被测行为——写满的文件系统失败是立即返回的）。
// 调用方必须 defer cancel。
func tctx(budget time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), budget)
}
