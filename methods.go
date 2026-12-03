package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/pengtang1024/kore-plugin-cron/internal/croncore"
	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// 请求处理预算：默认 5s；cron.run 同步执行任务需要 60s（再加 5s 余量），
// cron.logs 可能触发 journalctl 调用，给 15s。全部用 context.WithTimeout，
// defer cancel 释放——没有周期定时器（G-19）。
const (
	requestTimeout  = 5 * time.Second
	runTimeout      = 60 * time.Second
	runVerbTimeout  = runTimeout + 5*time.Second
	logsVerbTimeout = 15 * time.Second
	// runlogVerbTimeout 是 cron.runlog 的预算：只读本地 JSONL 尾部（最多 4 MiB），
	// 但轮转/大文件按行解析仍要时间，给 10s 不至于把内核请求拖满。
	runlogVerbTimeout = 10 * time.Second
	// migrateVerbTimeout 是 cron.migrate 的预算：读改写宿主 crontab 并备份，
	// 与内核的 post_upgrade 调用上限（15s）对齐，避免内核先超时而插件仍在写。
	migrateVerbTimeout = 15 * time.Second
)

// verbTimeout 返回各动词的处理预算。
func verbTimeout(verb string) time.Duration {
	switch verb {
	case "run":
		return runVerbTimeout
	case "logs":
		return logsVerbTimeout
	case "runlog":
		return runlogVerbTimeout
	case "migrate":
		return migrateVerbTimeout
	case "batch":
		return 120 * time.Second
	default:
		return requestTimeout
	}
}

// removeParams / replaceParams 用指针区分“缺省 index”和“显式 index=0”。
type removeParams struct {
	Index *int `json:"index"`
}

type replaceParams struct {
	Index    *int   `json:"index"`
	Schedule string `json:"schedule"`
	Command  string `json:"command"`
}

// dispatch 把请求分发为响应帧；第二个返回值表示收到 kore.shutdown。
func dispatch(request *pluginapi.Request, cfg *config, store *croncore.Store, logger *slog.Logger) (*pluginapi.Response, bool) {
	response := &pluginapi.Response{Type: pluginapi.TypeResponse, ID: request.ID, ReqID: request.ReqID}
	switch request.Method {
	case "kore.shutdown":
		response.Result = json.RawMessage(`{"ok":true}`)
		logger.Info("收到 kore.shutdown，优雅退出")
		return response, true
	case "kore.ping":
		response.Result = encode(pingResult())
		return response, false
	case "kore.reload":
		response.Result = json.RawMessage(`{"ok":true,"config_digest":""}`)
		return response, false
	}
	// 插件配置契约（PLUGIN-CONFIG §1）：<id>.config.get / <id>.config.set，
	// 同时兼容裸 config.get / config.set（与 cron 其它动词一致）。
	switch request.Method {
	case cfg.id + ".config.get", "config.get":
		result, perr := configGet(cfg)
		if perr != nil {
			response.Error = perr
			return response, false
		}
		response.Result = result
		return response, false
	case cfg.id + ".config.set", "config.set":
		result, perr := configSet(request.Params, cfg)
		if perr != nil {
			response.Error = perr
			return response, false
		}
		response.Result = result
		return response, false
	}
	verb, ok := cronVerb(request.Method, cfg.id)
	if !ok {
		response.Error = methodError(pluginapi.E_NOTFOUND, "未知方法: "+request.Method)
		return response, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), verbTimeout(verb))
	defer cancel()
	if perr := handleCronVerb(ctx, verb, request.Params, store, response); perr != nil {
		response.Error = perr
		response.Result = nil
	}
	return response, false
}

// cronVerb 把 <id>.<verb> 或裸 <verb> 归一为动词名。
func cronVerb(method, id string) (string, bool) {
	verb := strings.TrimPrefix(method, id+".")
	switch verb {
	case "list", "add", "remove", "replace", "logs", "runlog", "run", "enable", "disable", "templates", "batch", "migrate":
		return verb, true
	case "import.parse":
		return verb, true
	default:
		return "", false
	}
}

// handleCronVerb 执行 cron 方法，把 croncore 的业务错误映射为协议错误码。
func handleCronVerb(ctx context.Context, verb string, params json.RawMessage, store *croncore.Store, response *pluginapi.Response) *pluginapi.Error {
	switch verb {
	case "import.parse":
		// 计划任务迁移解析：只解析内核传来的源库字节，不读宿主文件、不写 crontab。
		result, perr := importCronParseHandler(params)
		if perr != nil {
			return perr
		}
		response.Result = encode(result)
		return nil
	case "migrate":
		// 升级后置动作（info.json.post_upgrade）：把存量 crontab 行从版本目录改写到
		// 稳定路径。幂等：已是稳定路径时不写盘、不产生备份。
		result, err := store.MigrateStaleBinaries(ctx)
		if err != nil {
			return mapCoreError(err)
		}
		response.Result = encode(result)
		return nil
	case "list":
		result, err := store.List(ctx)
		if err != nil {
			return mapCoreError(err)
		}
		response.Result = encode(result)
		return nil
	case "add":
		p, perr := parseAddParams(params)
		if perr != nil {
			return perr
		}
		result, err := store.Add(ctx, p)
		if err != nil {
			return mapCoreError(err)
		}
		response.Result = encode(result)
		return nil
	case "remove":
		index, perr := parseIndexParams(params)
		if perr != nil {
			return perr
		}
		result, err := store.Remove(ctx, index)
		if err != nil {
			return mapCoreError(err)
		}
		response.Result = encode(result)
		return nil
	case "replace":
		p, perr := parseReplaceParams(params)
		if perr != nil {
			return perr
		}
		result, err := store.Replace(ctx, p)
		if err != nil {
			return mapCoreError(err)
		}
		response.Result = encode(result)
		return nil
	case "logs":
		p, perr := parseLogsParams(params)
		if perr != nil {
			return perr
		}
		result, err := store.Logs(ctx, p)
		if err != nil {
			return mapCoreError(err)
		}
		response.Result = encode(result)
		return nil
	case "runlog":
		// 逐任务执行记录（定时执行由 wrapper 写、立即执行由 cron.run 写）。
		// 只读查询，不启动任何后台收集器（G-19）：读文件尾部即出结果。
		p, perr := parseRunlogParams(params)
		if perr != nil {
			return perr
		}
		result, err := store.Runlog(ctx, p)
		if err != nil {
			return mapCoreError(err)
		}
		response.Result = encode(result)
		return nil
	case "templates":
		result, err := store.Templates(ctx)
		if err != nil {
			return mapCoreError(err)
		}
		response.Result = encode(result)
		return nil
	case "batch":
		var p croncore.BatchParams
		if perr := decodeObject(params, &p); perr != nil {
			return perr
		}
		result, err := store.Batch(ctx, p)
		if err != nil {
			return mapCoreError(err)
		}
		response.Result = encode(result)
		return nil
	case "enable", "disable":
		index, perr := parseIndexParams(params)
		if perr != nil {
			return perr
		}
		result, err := store.SetEnabled(ctx, index, verb == "enable")
		if err != nil {
			return mapCoreError(err)
		}
		response.Result = encode(result)
		return nil
	case "run":
		p, perr := parseRunParams(params)
		if perr != nil {
			return perr
		}
		result, err := store.Run(ctx, p)
		if err != nil {
			return mapCoreError(err)
		}
		response.Result = encode(result)
		return nil
	default:
		return methodError(pluginapi.E_NOTFOUND, "未知方法: cron."+verb)
	}
}

// parseAddParams 校验 cron.add 入参必须是 JSON 对象。
func parseAddParams(raw json.RawMessage) (croncore.AddParams, *pluginapi.Error) {
	var p croncore.AddParams
	if perr := decodeObject(raw, &p); perr != nil {
		return p, perr
	}
	return p, nil
}

// parseIndexParams 解析 remove / enable / disable 共用的必填 index。
func parseIndexParams(raw json.RawMessage) (int, *pluginapi.Error) {
	var p removeParams
	if perr := decodeObject(raw, &p); perr != nil {
		return 0, perr
	}
	if p.Index == nil {
		return 0, methodError(pluginapi.E_INVALID, "index 必填")
	}
	return *p.Index, nil
}

// parseReplaceParams 解析 cron.replace 的必填 index / schedule / command。
func parseReplaceParams(raw json.RawMessage) (croncore.ReplaceParams, *pluginapi.Error) {
	var p replaceParams
	if perr := decodeObject(raw, &p); perr != nil {
		return croncore.ReplaceParams{}, perr
	}
	if p.Index == nil {
		return croncore.ReplaceParams{}, methodError(pluginapi.E_INVALID, "index 必填")
	}
	return croncore.ReplaceParams{Index: *p.Index, Schedule: p.Schedule, Command: p.Command}, nil
}

// parseLogsParams 解析 cron.logs 的 name / limit（都可选）。
func parseLogsParams(raw json.RawMessage) (croncore.LogsParams, *pluginapi.Error) {
	var p croncore.LogsParams
	if perr := decodeObject(raw, &p); perr != nil {
		return p, perr
	}
	return p, nil
}

// parseRunlogParams 解析 cron.runlog 的 name / since / until / limit（都可选）。
//
// 空对象 {} 是合法调用（A1：只读查询零参数不得报 E_INVALID），语义是"最近一批记录"。
func parseRunlogParams(raw json.RawMessage) (croncore.RunlogParams, *pluginapi.Error) {
	var p croncore.RunlogParams
	if perr := decodeObject(raw, &p); perr != nil {
		return p, perr
	}
	return p, nil
}

// parseRunParams 解析 cron.run 的 index / name，并确保至少给了一个定位符。
func parseRunParams(raw json.RawMessage) (croncore.RunParams, *pluginapi.Error) {
	var p struct {
		Index *int   `json:"index"`
		Name  string `json:"name"`
	}
	if perr := decodeObject(raw, &p); perr != nil {
		return croncore.RunParams{}, perr
	}
	if p.Index == nil && strings.TrimSpace(p.Name) == "" {
		return croncore.RunParams{}, methodError(pluginapi.E_INVALID, "index 或 name 必填")
	}
	return croncore.RunParams{Index: p.Index, Name: p.Name}, nil
}

// decodeObject 确保 raw 是 JSON 对象并反序列化到 dst。
func decodeObject(raw json.RawMessage, dst any) *pluginapi.Error {
	if len(raw) != 0 && string(raw) != "null" {
		if raw[0] != '{' {
			return methodError(pluginapi.E_INVALID, "params 必须是 JSON 对象")
		}
		if err := json.Unmarshal(raw, dst); err != nil {
			return methodError(pluginapi.E_INVALID, "params 解析失败: "+err.Error())
		}
	}
	return nil
}

// mapCoreError 把 croncore 哨兵错误映射为协议错误码。
func mapCoreError(err error) *pluginapi.Error {
	switch {
	case errors.Is(err, croncore.ErrInvalidParam):
		return methodError(pluginapi.E_INVALID, err.Error())
	case errors.Is(err, croncore.ErrNotFound):
		return methodError(pluginapi.E_NOTFOUND, err.Error())
	case errors.Is(err, croncore.ErrBusy), errors.Is(err, croncore.ErrDisabled):
		return methodError(pluginapi.E_CONFLICT, err.Error())
	case errors.Is(err, croncore.ErrTimeout), errors.Is(err, croncore.ErrInterrupted):
		return methodError(pluginapi.E_UPSTREAM, err.Error())
	default:
		return methodError(pluginapi.E_INTERNAL, err.Error())
	}
}

// methodError 构造协议错误体。
func methodError(code string, msg string) *pluginapi.Error {
	return &pluginapi.Error{Code: code, Message: msg}
}

// encode 序列化结构化结果为 RawMessage。
func encode(v any) json.RawMessage {
	data, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return data
}
