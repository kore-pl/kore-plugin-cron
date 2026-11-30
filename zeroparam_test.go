package main

import (
	"encoding/json"
	"io"
	"log/slog"
	"testing"

	"github.com/pengtang1024/kore-plugin-cron/internal/croncore"
	"github.com/pengtang1024/kore-plugin-cron/internal/cronfake"
	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// TestMigrateZeroParamWriteIsNotInvalid 是 G-33 规则 A1（写操作零参数不得返回
// E_INVALID）的 in-process 回归证明。
//
// cron.migrate 是 system:admin 写方法（info.json 的 post_upgrade 钩子）：它把存量
// crontab 里指向版本目录的 wrapper 行改写为稳定路径，契约上不需要任何入参。
// 本用例用 cronfake 假 crontab 替换真实系统 crontab（临时目录 + PATH 前置），
// 经与真实请求同一入口 dispatch() 传空对象 {}，断言：
//   - 结果不是 E_INVALID（A1 要消灭的失效模式：用户点一下就收到「参数非法」）；
//   - go test 临时二进制不在安装布局，结果必须是「跳过 + 说明原因」且没有写盘；
//   - 假 crontab 内容未变，证明没有触碰真实系统状态。
func TestMigrateZeroParamWriteIsNotInvalid(t *testing.T) {
	fake, err := cronfake.Install(t.TempDir())
	if err != nil {
		t.Fatalf("安装假 crontab 失败: %v", err)
	}
	fake.Use(t)
	if err := fake.Seed("0 3 * * * echo hello\n"); err != nil {
		t.Fatalf("预置假 crontab 失败: %v", err)
	}
	before, err := fake.Content()
	if err != nil {
		t.Fatalf("读取假 crontab 基线失败: %v", err)
	}

	store := croncore.NewStore()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	// 与真实请求同一入口：零参数写操作 cron.migrate {}。
	response := call(t, store, logger, "cron.migrate", "{}")
	if response.Error != nil && response.Error.Code == pluginapi.E_INVALID {
		t.Fatalf("写操作零参数返回 E_INVALID（A1 违规）: code=%s message=%q",
			response.Error.Code, response.Error.Message)
	}
	if response.Error != nil {
		// 允许 E_NEED_ROOT / E_UNAVAILABLE / E_CONFIRM_REQUIRED 等真实降级态；
		// 本用例走假 crontab + 非安装布局，实际契约结果应为成功跳过。
		t.Fatalf("cron.migrate 零参数应成功跳过，实际错误: %s %s", response.Error.Code, response.Error.Message)
	}

	var result croncore.MigrateResult
	if err := json.Unmarshal(response.Result, &result); err != nil {
		t.Fatalf("解析 migrate 结果失败: %v", err)
	}
	// go test 临时二进制不在 <root>/<id>/<version>/bin/<id> 安装布局：
	// 迁移必须「跳过并说明原因」，不能报错、也不能假装迁移成功
	// （与 TestPostUpgradeHookDeclaredAndImplemented 同一口径）。
	if result.Rewritten != 0 {
		t.Fatalf("非安装布局不应改写任何行，实际 rewritten=%d", result.Rewritten)
	}
	if result.Note == "" {
		t.Fatalf("跳过必须给出原因，实际 %+v", result)
	}

	after, err := fake.Content()
	if err != nil {
		t.Fatalf("读取假 crontab 结果失败: %v", err)
	}
	if after != before {
		t.Fatalf("假 crontab 不应被改动: before=%q after=%q", before, after)
	}
}
