package main

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// 计划任务迁移解析（原内核 siteimport_cron.go 的业务语义）：只读 SQLite 页解析 +
// 面板周期映射 + 任务规范化。内核只负责定位并读取源库字节，解析全部在本插件。

const (
	// cronImportMaxDBBytes 是源数据库文件大小上限；任务表远小于此，超限说明指错了文件。
	cronImportMaxDBBytes = 64 << 20
	// cronImportMaxPageBytes 是单页读取上限（SQLite 页最大 65536）。
	cronImportMaxPageBytes = 1 << 16
	// cronImportMaxRows 是单表读取行数上限，防止异常文件把内存拖满。
	cronImportMaxRows = 500
	// cronImportMaxPayload 是单条记录的载荷上限（正常任务行 < 4 KiB）。
	cronImportMaxPayload = 1 << 20
	// cronImportMaxTasks 是单次返回的任务条数上限。
	cronImportMaxTasks = 200
	// cronImportMaxCommandBytes 与 cron 插件 ValidateCommand 的上限一致（512 字节）。
	cronImportMaxCommandBytes = 512
)

// errCronImportNotSQLite 表示目标文件不是 SQLite 数据库（指错了文件）。
var errCronImportNotSQLite = errors.New("不是 SQLite 数据库文件（文件头不是 \"SQLite format 3\"）")

// ── 只读 SQLite 读取器 ────────────────────────────────────────────────────
//
// 只实现「按表名找 rootpage → 遍历表 B-tree → 解记录」这条读路径：
// 页头、单元指针、varint、serial type、溢出页链。没有写路径、没有 SQL 解析、
// 没有索引使用（全表扫描），因此不可能改动源文件。

type cronReadSQLite struct {
	data     []byte // 内核读到的源库字节（插件无宿主读权限，只能解析传来的内容）
	pageSize int
	usable   int // 每页可用字节（页大小 - 保留字节数）
	pages    int // 文件头声明的页数；0 表示未知（读时按数据长度兜底）
}

// openCronReadSQLiteBytes 校验文件头并在内存里解析（只读，不解析 schema）。
func openCronReadSQLiteBytes(data []byte) (*cronReadSQLite, error) {
	if len(data) > cronImportMaxDBBytes {
		return nil, fmt.Errorf("数据库 %d 字节超过 %d 字节上限；请确认选的是面板的任务库",
			len(data), cronImportMaxDBBytes)
	}
	if len(data) < 100 {
		return nil, fmt.Errorf("文件不足 100 字节：%w", errCronImportNotSQLite)
	}
	if string(data[:16]) != "SQLite format 3\x00" {
		return nil, errCronImportNotSQLite
	}
	pageSize := int(binary.BigEndian.Uint16(data[16:18]))
	if pageSize == 1 { // 65536 在文件头里写成 1
		pageSize = cronImportMaxPageBytes
	}
	if pageSize < 512 || pageSize > cronImportMaxPageBytes || pageSize&(pageSize-1) != 0 {
		return nil, fmt.Errorf("数据库页大小 %d 非法（疑似损坏）", pageSize)
	}
	reserved := int(data[20])
	if reserved >= pageSize {
		return nil, fmt.Errorf("数据库保留字节数 %d 非法（疑似损坏）", reserved)
	}
	pages := int(binary.BigEndian.Uint32(data[28:32]))
	return &cronReadSQLite{data: data, pageSize: pageSize, usable: pageSize - reserved, pages: pages}, nil
}

// Close 释放内存（接口保留，便于与旧调用口径一致）。
func (d *cronReadSQLite) Close() error { return nil }

// readPage 读第 pgno 页（1 起）。
func (d *cronReadSQLite) readPage(pgno int) ([]byte, error) {
	if pgno <= 0 {
		return nil, fmt.Errorf("页号 %d 非法", pgno)
	}
	if d.pages > 0 && pgno > d.pages {
		return nil, fmt.Errorf("页号 %d 超出数据库页数 %d（文件可能被截断）", pgno, d.pages)
	}
	off := (pgno - 1) * d.pageSize
	if off < 0 || off+d.pageSize > len(d.data) {
		return nil, fmt.Errorf("页 %d 不完整（读到 %d / %d 字节）", pgno, len(d.data)-off, d.pageSize)
	}
	buf := make([]byte, d.pageSize)
	copy(buf, d.data[off:off+d.pageSize])
	return buf, nil
}

// walkingLimit 是 B-tree 遍历的页数与深度上限（损坏文件会互相引用成环）。
const (
	cronSQLiteMaxTreePages = 4096
	cronSQLiteMaxTreeDepth = 32
)

// walkTable 遍历以 root 为根的**表** B-tree，按行号回调每条记录的载荷。
func (d *cronReadSQLite) walkTable(root int, fn func(rowid int64, payload []byte) error) error {
	visited := make(map[int]bool, 16)
	count := 0
	var walk func(pgno, depth int) error
	walk = func(pgno, depth int) error {
		if depth > cronSQLiteMaxTreeDepth {
			return fmt.Errorf("B-tree 深度超过 %d，疑似文件损坏", cronSQLiteMaxTreeDepth)
		}
		if visited[pgno] {
			return fmt.Errorf("B-tree 页 %d 被重复引用，疑似文件损坏", pgno)
		}
		visited[pgno] = true
		count++
		if count > cronSQLiteMaxTreePages {
			return fmt.Errorf("B-tree 页数超过 %d，疑似文件损坏", cronSQLiteMaxTreePages)
		}
		page, err := d.readPage(pgno)
		if err != nil {
			return err
		}
		hdr := 0
		if pgno == 1 { // 第 1 页前 100 字节是数据库文件头
			hdr = 100
		}
		if hdr+8 > len(page) {
			return fmt.Errorf("页 %d 头部越界", pgno)
		}
		typ := page[hdr]
		interior := typ == 0x05
		if !interior && typ != 0x0d {
			return fmt.Errorf("页 %d 不是表 B-tree 页（类型 0x%02x）", pgno, typ)
		}
		ncell := int(binary.BigEndian.Uint16(page[hdr+3 : hdr+5]))
		ptrBase := hdr + 8
		if interior {
			ptrBase = hdr + 12
		}
		if ptrBase+2*ncell > len(page) {
			return fmt.Errorf("页 %d 的单元指针数组越界", pgno)
		}
		for i := 0; i < ncell; i++ {
			off := int(binary.BigEndian.Uint16(page[ptrBase+2*i : ptrBase+2*i+2]))
			if off <= 0 || off+4 > len(page) {
				return fmt.Errorf("页 %d 第 %d 个单元偏移非法", pgno, i)
			}
			if interior {
				if err := walk(int(binary.BigEndian.Uint32(page[off:off+4])), depth+1); err != nil {
					return err
				}
				continue
			}
			payload, rowid, err := d.readCellPayload(page, off)
			if err != nil {
				return err
			}
			if err := fn(rowid, payload); err != nil {
				return err
			}
		}
		if interior { // 最右子页在页头偏移 8
			return walk(int(binary.BigEndian.Uint32(page[hdr+8:hdr+12])), depth+1)
		}
		return nil
	}
	return walk(root, 0)
}

// readCellPayload 读取表叶子单元：载荷长度 varint + 行号 varint + 本地载荷 + 溢出页链。
func (d *cronReadSQLite) readCellPayload(page []byte, off int) ([]byte, int64, error) {
	payloadLen, n1, ok := cronSQLiteVarint(page, off)
	if !ok {
		return nil, 0, fmt.Errorf("载荷长度 varint 非法")
	}
	rowid, n2, ok := cronSQLiteVarint(page, off+n1)
	if !ok {
		return nil, 0, fmt.Errorf("行号 varint 非法")
	}
	if payloadLen < 0 || payloadLen > cronImportMaxPayload {
		return nil, 0, fmt.Errorf("记录载荷 %d 字节超出上限", payloadLen)
	}
	start := off + n1 + n2
	maxLocal := d.usable - 35
	minLocal := (d.usable-12)*32/255 - 23
	local := int(payloadLen)
	if local > maxLocal {
		local = minLocal + (int(payloadLen)-minLocal)%(d.usable-4)
		if local > maxLocal {
			local = minLocal
		}
	}
	if start+local > len(page) {
		return nil, 0, fmt.Errorf("记录本地载荷越界")
	}
	buf := make([]byte, 0, int(payloadLen))
	buf = append(buf, page[start:start+local]...)
	next := 0
	if len(buf) < int(payloadLen) {
		if start+local+4 > len(page) {
			return nil, 0, fmt.Errorf("溢出页指针越界")
		}
		next = int(binary.BigEndian.Uint32(page[start+local : start+local+4]))
	}
	for len(buf) < int(payloadLen) && next > 0 {
		over, err := d.readPage(next)
		if err != nil {
			return nil, 0, err
		}
		next = int(binary.BigEndian.Uint32(over[0:4]))
		need := int(payloadLen) - len(buf)
		if room := d.usable - 4; need > room {
			need = room
		}
		if 4+need > len(over) {
			return nil, 0, fmt.Errorf("溢出页 %d 数据不足", next)
		}
		buf = append(buf, over[4:4+need]...)
	}
	if len(buf) < int(payloadLen) {
		return nil, 0, fmt.Errorf("溢出页链在 %d / %d 字节处断裂", len(buf), payloadLen)
	}
	return buf, rowid, nil
}

// cronSQLiteVarint 解析 SQLite 的大端可变长整数（1–9 字节）。
func cronSQLiteVarint(buf []byte, off int) (int64, int, bool) {
	var v int64
	for i := 0; i < 9; i++ {
		if off+i >= len(buf) {
			return 0, 0, false
		}
		b := buf[off+i]
		if i == 8 {
			return v<<8 | int64(b), 9, true
		}
		v = v<<7 | int64(b&0x7f)
		if b < 0x80 {
			return v, i + 1, true
		}
	}
	return 0, 0, false
}

// cronSQLiteDecodeRecord 把一条记录载荷解成字符串列值（NULL 用空串表示）。
// 只保留文本/整数/浮点三种可读类型；BLOB 列不参与任务解析，直接给空串。
func cronSQLiteDecodeRecord(payload []byte) ([]string, error) {
	hdrLen, n, ok := cronSQLiteVarint(payload, 0)
	if !ok || hdrLen < 1 || int(hdrLen) > len(payload) {
		return nil, fmt.Errorf("记录头长度非法")
	}
	var types []int64
	for p := n; p < int(hdrLen); {
		t, m, ok := cronSQLiteVarint(payload, p)
		if !ok || m <= 0 {
			return nil, fmt.Errorf("记录类型 varint 非法")
		}
		types = append(types, t)
		p += m
	}
	body := int(hdrLen)
	out := make([]string, 0, len(types))
	for _, t := range types {
		size, kind := cronSQLiteSerialSize(t)
		if body+size > len(payload) {
			return nil, fmt.Errorf("记录体越界")
		}
		raw := payload[body : body+size]
		body += size
		switch kind {
		case 'n':
			out = append(out, "")
		case 'i':
			out = append(out, strconv.FormatInt(cronSQLiteBigEndianInt(raw), 10))
		case 'f':
			bits := uint64(0)
			for _, b := range raw {
				bits = bits<<8 | uint64(b)
			}
			out = append(out, strconv.FormatFloat(math.Float64frombits(bits), 'g', -1, 64))
		case 'c':
			if t == 8 {
				out = append(out, "0")
			} else {
				out = append(out, "1")
			}
		default: // 's' 文本 / 'b' BLOB
			out = append(out, string(raw))
		}
	}
	return out, nil
}

// cronSQLiteSerialSize 返回 serial type 的字节数与种类（n 空 / i 整数 / f 浮点 / c 常量 / s 文本 / b BLOB）。
func cronSQLiteSerialSize(t int64) (int, byte) {
	switch t {
	case 0, 10, 11:
		return 0, 'n'
	case 1, 2, 3, 4, 5, 6:
		return []int{1, 2, 3, 4, 6, 8}[t-1], 'i'
	case 7:
		return 8, 'f'
	case 8, 9:
		return 0, 'c'
	}
	if t >= 12 && t%2 == 0 {
		return int((t - 12) / 2), 'b'
	}
	return int((t - 13) / 2), 's'
}

// cronSQLiteBigEndianInt 把 1–8 字节大端补码转 int64（保留符号位）。
func cronSQLiteBigEndianInt(raw []byte) int64 {
	if len(raw) == 0 {
		return 0
	}
	v := int64(int8(raw[0]))
	for _, b := range raw[1:] {
		v = v<<8 | int64(b)
	}
	return v
}

// ── 表结构：从 sqlite_master 找表名 → rootpage / 列名 ────────────────────

// cronSQLiteTable 是一张表的定位与列名（按定义顺序）。
type cronSQLiteTable struct {
	Root    int
	Columns []string
}

// findTable 在 sqlite_master 里按表名（大小写不敏感）找表。
func (d *cronReadSQLite) findTable(name string) (cronSQLiteTable, error) {
	var found cronSQLiteTable
	var walkErr error
	err := d.walkTable(1, func(_ int64, payload []byte) error {
		vals, err := cronSQLiteDecodeRecord(payload)
		if err != nil { // 单条 schema 记录坏了不致命：跳过
			return nil
		}
		if len(vals) < 5 {
			return nil
		}
		typ, tblName, root, sql := vals[0], vals[1], vals[3], vals[4]
		if !strings.EqualFold(strings.TrimSpace(typ), "table") || !strings.EqualFold(tblName, name) {
			return nil
		}
		rootPage, convErr := strconv.Atoi(strings.TrimSpace(root))
		if convErr != nil || rootPage <= 1 {
			walkErr = fmt.Errorf("表 %s 的 rootpage=%q 非法", name, root)
			return io.EOF
		}
		found = cronSQLiteTable{Root: rootPage, Columns: parseCronSQLiteColumns(sql)}
		return io.EOF
	})
	if errors.Is(err, io.EOF) {
		err = nil
	}
	if err != nil {
		return cronSQLiteTable{}, err
	}
	if walkErr != nil {
		return cronSQLiteTable{}, walkErr
	}
	if found.Root == 0 {
		return cronSQLiteTable{}, fmt.Errorf("数据库里没有表 %s", name)
	}
	return found, nil
}

// parseCronSQLiteColumns 从 CREATE TABLE 语句里取列名（按定义顺序）。
// 只做括号内顶层逗号切分；表级约束（PRIMARY/UNIQUE/CHECK/FOREIGN/CONSTRAINT）跳过。
func parseCronSQLiteColumns(create string) []string {
	open := strings.IndexByte(create, '(')
	closeIdx := strings.LastIndexByte(create, ')')
	if open < 0 || closeIdx <= open {
		return nil
	}
	body := create[open+1 : closeIdx]
	var out []string
	depth, start := 0, 0
	flush := func(part string) {
		part = strings.TrimSpace(part)
		if part == "" {
			return
		}
		name := part
		if i := strings.IndexAny(name, " \t\r\n("); i >= 0 {
			name = name[:i]
		}
		name = strings.Trim(name, "\"`'[]")
		switch strings.ToUpper(name) {
		case "PRIMARY", "UNIQUE", "CHECK", "FOREIGN", "CONSTRAINT":
			return
		}
		if name != "" {
			out = append(out, name)
		}
	}
	for i := 0; i < len(body); i++ {
		switch body[i] {
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				flush(body[start:i])
				start = i + 1
			}
		}
	}
	flush(body[start:])
	return out
}

// cronSQLiteRow 是一行的列名 → 值视图（列名大小写不敏感）。
// 内部解析期临时结构，对外一律收口成显式 DTO（G-24）。
type cronSQLiteRow struct {
	columns []string
	values  []string
}

// col 取列值；列不存在返回空串与 false。
func (r cronSQLiteRow) col(names ...string) (string, bool) {
	for _, want := range names {
		for i, c := range r.columns {
			if strings.EqualFold(c, want) && i < len(r.values) {
				return strings.TrimSpace(r.values[i]), true
			}
		}
	}
	return "", false
}

// readRows 全表扫描目标表，按行回调。
func (d *cronReadSQLite) readRows(tbl cronSQLiteTable, fn func(rowid int64, row cronSQLiteRow)) (int, error) {
	n := 0
	err := d.walkTable(tbl.Root, func(rowid int64, payload []byte) error {
		vals, err := cronSQLiteDecodeRecord(payload)
		if err != nil {
			return nil // 单行坏了跳过，不整表失败
		}
		if len(vals) > len(tbl.Columns) {
			vals = vals[:len(tbl.Columns)]
		}
		n++
		fn(rowid, cronSQLiteRow{columns: tbl.Columns, values: vals})
		if n >= cronImportMaxRows {
			return io.EOF
		}
		return nil
	})
	if errors.Is(err, io.EOF) {
		err = nil
	}
	return n, err
}

type cronSchedule struct {
	Expr   string
	Label  string
	Note   string
	Reason string
	OK     bool
}

// cronDigits 把 "5" / "05" / " 5 " 解析为整数；空串或非数字返回 false。
func cronDigits(s string) (int, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, false
	}
	return n, true
}

// mapBTCronSchedule 把宝塔的「type + where1/where2 + minute/hour/day/week」翻成五段表达式。
//
// 宝塔的周期类型（UI 实际的八种）：minute / minute-n / hour / hour-n / day / day-n /
// week / month。其它 type 一律不猜——原样展示并写清原因。
func mapBTCronSchedule(typ, where1, where2, minute, hour, day, week string) cronSchedule {
	kind := strings.ToLower(strings.TrimSpace(typ))
	raw := fmt.Sprintf("type=%s where1=%s where2=%s minute=%s hour=%s day=%s week=%s",
		typ, where1, where2, minute, hour, day, week)
	m := cronDigitsOr(minute, 0)
	switch kind {
	case "minute":
		return cronSchedule{Expr: "* * * * *", Label: "每分钟", OK: true}
	case "minute-n":
		n, ok := cronDigits(where1)
		if !ok || n < 1 || n > 59 {
			return cronSchedule{Label: "每 " + strings.TrimSpace(where1) + " 分钟",
				Reason: "宝塔的间隔值「" + strings.TrimSpace(where1) + "」不是 1–59 的整数，无法表达（" + raw + "）"}
		}
		out := cronSchedule{Expr: fmt.Sprintf("*/%d * * * *", n), Label: fmt.Sprintf("每 %d 分钟", n), OK: true}
		if 60%n != 0 {
			out.Note = fmt.Sprintf("cron 的 */%d 按整点对齐，跨小时最后一段会短于 %d 分钟（宝塔生成的 crontab 也是这个行为）", n, n)
		}
		return out
	case "hour":
		if m, ok := cronDigits(minute); ok {
			return cronSchedule{Expr: fmt.Sprintf("%d * * * *", m), Label: fmt.Sprintf("每小时第 %d 分钟", m), OK: true}
		}
		return cronSchedule{Label: "每小时", Reason: "宝塔没记录小时任务的分钟值（" + raw + "）"}
	case "hour-n":
		n, ok := cronDigits(where1)
		if !ok || n < 1 || n > 23 {
			return cronSchedule{Label: "每 " + strings.TrimSpace(where1) + " 小时",
				Reason: "宝塔的间隔值「" + strings.TrimSpace(where1) + "」不是 1–23 的整数，无法表达（" + raw + "）"}
		}
		out := cronSchedule{Expr: fmt.Sprintf("%d */%d * * *", m, n), Label: fmt.Sprintf("每 %d 小时（第 %d 分钟）", n, m), OK: true}
		if 24%n != 0 {
			out.Note = fmt.Sprintf("cron 的 */%d 按 0 点对齐，跨天最后一段会短于 %d 小时（宝塔生成的 crontab 也是这个行为）", n, n)
		}
		return out
	case "day":
		mm, okM := cronDigits(minute)
		hh, okH := cronDigits(hour)
		if !okM || !okH {
			return cronSchedule{Label: "每天", Reason: "宝塔没记录具体的时/分值（" + raw + "）"}
		}
		return cronSchedule{Expr: fmt.Sprintf("%d %d * * *", mm, hh),
			Label: fmt.Sprintf("每天 %02d:%02d", hh, mm), OK: true}
	case "day-n":
		n, ok := cronDigits(where1)
		if !ok || n < 1 || n > 31 {
			return cronSchedule{Label: "每 " + strings.TrimSpace(where1) + " 天",
				Reason: "宝塔的间隔值「" + strings.TrimSpace(where1) + "」不是 1–31 的整数，无法表达（" + raw + "）"}
		}
		mm, okM := cronDigits(minute)
		hh, okH := cronDigits(hour)
		if !okM || !okH {
			return cronSchedule{Label: fmt.Sprintf("每 %d 天", n), Reason: "宝塔没记录具体的时/分值（" + raw + "）"}
		}
		return cronSchedule{Expr: fmt.Sprintf("%d %d */%d * *", mm, hh, n),
			Label: fmt.Sprintf("每 %d 天 %02d:%02d", n, hh, mm), OK: true,
			Note: fmt.Sprintf("cron 的 */%d 按每月 1 号对齐，月末最后一段会短于 %d 天（宝塔生成的 crontab 也是这个行为）", n, n)}
	case "week":
		w, okW := cronDigits(week)
		if !okW || w < 1 || w > 7 {
			return cronSchedule{Label: "每周",
				Reason: "宝塔的星期值「" + strings.TrimSpace(week) + "」不是 1–7（1=周一 … 7=周日），无法表达（" + raw + "）"}
		}
		mm, okM := cronDigits(minute)
		hh, okH := cronDigits(hour)
		if !okM || !okH {
			return cronSchedule{Label: "每周", Reason: "宝塔没记录具体的时/分值（" + raw + "）"}
		}
		dow := w // 宝塔与 cron 同为 1=周一 … 6=周六；周日统一写成 0
		if w == 7 {
			dow = 0
		}
		return cronSchedule{Expr: fmt.Sprintf("%d %d * * %d", mm, hh, dow),
			Label: fmt.Sprintf("每周%s %02d:%02d", cronWeekdayCN(w), hh, mm), OK: true}
	case "month":
		d, okD := cronDigits(day)
		if !okD || d < 1 || d > 31 {
			return cronSchedule{Label: "每月",
				Reason: "宝塔的日值「" + strings.TrimSpace(day) + "」不是 1–31，无法表达（" + raw + "）"}
		}
		mm, okM := cronDigits(minute)
		hh, okH := cronDigits(hour)
		if !okM || !okH {
			return cronSchedule{Label: "每月", Reason: "宝塔没记录具体的时/分值（" + raw + "）"}
		}
		return cronSchedule{Expr: fmt.Sprintf("%d %d %d * *", mm, hh, d),
			Label: fmt.Sprintf("每月 %d 号 %02d:%02d", d, hh, mm), OK: true}
	}
	label := "未知周期"
	if kind != "" {
		label = "周期类型 " + kind
	}
	return cronSchedule{Label: label,
		Reason: "宝塔的周期类型「" + strings.TrimSpace(typ) + "」不在本页支持的八种之内，没有把握一一对应到 cron 表达式，请手工确认周期（" + raw + "）"}
}

// cronDigitsOr 解析整数，失败时返回兜底值。
func cronDigitsOr(s string, fallback int) int {
	if n, ok := cronDigits(s); ok {
		return n
	}
	return fallback
}

// cronWeekdayCN 把宝塔星期值（1=周一 … 7=周日）翻成中文。
func cronWeekdayCN(w int) string {
	names := map[int]string{1: "一", 2: "二", 3: "三", 4: "四", 5: "五", 6: "六", 7: "日"}
	if name, ok := names[w]; ok {
		return name
	}
	return strconv.Itoa(w)
}

// mapOnePanelSchedule 校验 1Panel 存的 cron 表达式（它已经是 cron 语法）。
//
// 1Panel 用 robfig/cron 的五段表达式；少数任务存六段（带秒），cron 插件只支持五段，
// 这时**不改写**（去掉秒会改变触发时刻），原样展示并让用户手工确认。
func mapOnePanelSchedule(spec string) cronSchedule {
	raw := strings.TrimSpace(spec)
	if raw == "" {
		return cronSchedule{Label: "（空）", Reason: "1Panel 的任务没有周期表达式（spec 为空），无法迁移"}
	}
	fields := strings.Fields(raw)
	switch len(fields) {
	case 5:
		if cronScheduleSyntaxOK(fields) {
			return cronSchedule{Expr: strings.Join(fields, " "), Label: "cron " + strings.Join(fields, " "), OK: true}
		}
		return cronSchedule{Label: "cron " + raw,
			Reason: "1Panel 的表达式「" + raw + "」不是 cron 插件支持的五段语法（只支持 *、数字、a-b、*/n、逗号列表）"}
	case 6:
		return cronSchedule{Label: "cron " + raw,
			Reason: "1Panel 存的是六段（带秒）表达式「" + raw + "」；cron 插件只支持五段，去掉秒值会改变触发时刻，请手工改写后再建"}
	default:
		return cronSchedule{Label: "cron " + raw,
			Reason: fmt.Sprintf("1Panel 的表达式「%s」有 %d 段；cron 插件只支持五段", raw, len(fields))}
	}
}

// cronScheduleSyntaxOK 按 cron 插件同口径校验五段表达式（不计算触发时间）。
func cronScheduleSyntaxOK(fields []string) bool {
	if len(fields) != 5 {
		return false
	}
	bounds := [5][2]int{{0, 59}, {0, 23}, {1, 31}, {1, 12}, {0, 7}}
	for i, field := range fields {
		for _, item := range strings.Split(field, ",") {
			if !cronFieldItemOK(item, bounds[i][0], bounds[i][1]) {
				return false
			}
		}
	}
	return true
}

// cronFieldItemOK 校验单个 crontab 项：* / n / a-b / */n / a-b/n。
func cronFieldItemOK(item string, lo, hi int) bool {
	base := item
	if idx := strings.IndexByte(item, '/'); idx >= 0 {
		base = item[:idx]
		step, ok := cronDigits(item[idx+1:])
		if !ok || step <= 0 {
			return false
		}
	}
	if base == "*" {
		return true
	}
	if idx := strings.IndexByte(base, '-'); idx >= 0 {
		a, okA := cronDigits(base[:idx])
		b, okB := cronDigits(base[idx+1:])
		return okA && okB && a >= lo && b <= hi && a <= b
	}
	n, ok := cronDigits(base)
	return ok && n >= lo && n <= hi
}

// ── 规范化任务 DTO ────────────────────────────────────────────────────────

// cronImportTask 是一条可预览的迁移任务（显式 DTO，G-24）。
//
// Command 是**原样**命令（这条任务在源面板上执行什么就展示什么）；
// 口令类参数只标注风险，不改写、不解析取值（G-30）。
type cronImportTask struct {
	ID            string   `json:"id"`
	Panel         string   `json:"panel"`
	PanelLabel    string   `json:"panel_label"`
	SourceDB      string   `json:"source_db"`
	Name          string   `json:"name"`
	Command       string   `json:"command"`
	Schedule      string   `json:"schedule"`
	ScheduleOK    bool     `json:"schedule_ok"`
	ScheduleText  string   `json:"schedule_text"`
	ScheduleNote  string   `json:"schedule_note"`
	Enabled       bool     `json:"enabled"`
	LogPolicy     string   `json:"log_policy"`
	LogNote       string   `json:"log_note"`
	Risks         []string `json:"risks"`
	Importable    bool     `json:"importable"`
	Reason        string   `json:"reason"`
	Hint          string   `json:"hint"`
	Duplicate     bool     `json:"duplicate"`
	DuplicateNote string   `json:"duplicate_note"`
}

func sortCronImportTasks(tasks []cronImportTask) {
	sort.SliceStable(tasks, func(i, j int) bool {
		if tasks[i].Enabled != tasks[j].Enabled {
			return tasks[i].Enabled
		}
		if tasks[i].Name != tasks[j].Name {
			return tasks[i].Name < tasks[j].Name
		}
		return tasks[i].ID < tasks[j].ID
	})
}

// normalizeCronImportRow 把一行源数据翻成规范化任务（两面板字段映射都收口在这里）。
func normalizeCronImportRow(def cronImportPanelDef, table, dbPath string, rowid int64, row cronSQLiteRow) cronImportTask {
	task := cronImportTask{
		Panel: def.ID, PanelLabel: def.Label, SourceDB: dbPath,
		Risks: []string{}, Enabled: true,
	}
	if def.ID == "bt" {
		normalizeBTCronTask(&task, row, rowid)
	} else {
		normalizeOnePanelCronTask(&task, row, rowid)
	}
	task.ID = fmt.Sprintf("%s:%d:%s", def.ID, rowid, task.Name)
	task.ScheduleOK = task.Schedule != ""
	task.Risks = append(task.Risks, cronCommandRisks(task.Command)...)
	if task.Command == "" {
		if task.Reason == "" {
			task.Reason = "这条任务没有可展示的命令正文"
			task.Hint = "请到「计划任务」页手工新建该任务"
		}
		return task
	}
	if !task.ScheduleOK && task.Reason == "" {
		task.Reason = "这条任务的周期无法表达成 cron 五段表达式"
		if task.Hint == "" {
			task.Hint = "请到「计划任务」页手工新建该任务，周期按原面板的「" + task.ScheduleText + "」重设"
		}
	}
	if len([]byte(task.Command)) > cronImportMaxCommandBytes {
		task.Reason = fmt.Sprintf("命令 %d 字节，超过 cron 插件的 512 字节上限；请拆短或改成执行本地脚本",
			len([]byte(task.Command)))
		task.Hint = "把脚本存到本机（如 /usr/local/bin/xxx.sh），再用单行命令 bash /usr/local/bin/xxx.sh 建任务"
		return task
	}
	if strings.ContainsAny(task.Command, "\r\n") {
		task.Reason = "原任务是**多行脚本**（面板会把它写成脚本文件再执行）；cron 插件的命令只能是单行"
		task.Hint = "把这整段脚本保存到本机文件（如 /usr/local/bin/xxx.sh，chmod +x），再用单行命令 bash /usr/local/bin/xxx.sh 建任务"
		return task
	}
	task.Importable = task.Reason == ""
	return task
}

// normalizeBTCronTask 映射宝塔 crontab 表字段。
//
// 读到的列（名字大小写不敏感，缺列不报错）：name / type / where1 / where2 /
// minute / hour / day / week / sType / sBody / status / echo / save / user。
func normalizeBTCronTask(task *cronImportTask, row cronSQLiteRow, rowid int64) {
	name, _ := row.col("name")
	task.Name = strings.TrimSpace(name)
	if task.Name == "" {
		task.Name = fmt.Sprintf("宝塔任务 %d", rowid)
	}
	command, _ := row.col("sBody")
	task.Command = strings.TrimSpace(command)
	sType, _ := row.col("sType")
	switch strings.ToLower(strings.TrimSpace(sType)) {
	case "", "toshell":
		// toShell 是普通 shell 命令；空 sType 按 shell 处理并在附加说明里写清假设。
		if strings.TrimSpace(sType) == "" {
			task.ScheduleNote = cronJoinNote(task.ScheduleNote, "原任务没有标注执行方式（sType 为空），按 shell 命令导入")
		}
	case "tourl":
		task.Reason = "宝塔的 URL 任务（toUrl）把地址与请求参数分开存，面板自己生成 curl 调用；cron 插件只能保存一条 shell 命令，无法原样迁移"
		task.Hint = "用 curl 手工重写该请求后，在「计划任务」页新建；原地址见下方展示的命令"
	default:
		task.Reason = "宝塔的任务执行方式是「" + sType + "」（不是 shell 命令），无法原样迁移到 cron 插件"
		task.Hint = "把该任务改写成一条 shell 命令后手工新建"
	}
	where1, _ := row.col("where1")
	where2, _ := row.col("where2")
	minute, _ := row.col("minute")
	hour, _ := row.col("hour")
	day, _ := row.col("day")
	week, _ := row.col("week")
	typ, _ := row.col("type")
	// 老版本宝塔只写 where1/where2：day/week/month 的 where1 是时、where2 是分。
	if strings.EqualFold(strings.TrimSpace(typ), "day") || strings.EqualFold(strings.TrimSpace(typ), "week") ||
		strings.EqualFold(strings.TrimSpace(typ), "month") {
		if minute == "" {
			minute = where2
		}
		if hour == "" {
			hour = where1
		}
	}
	sched := mapBTCronSchedule(typ, where1, where2, minute, hour, day, week)
	task.Schedule, task.ScheduleText = sched.Expr, sched.Label
	task.ScheduleNote = cronJoinNote(task.ScheduleNote, sched.Note)
	if !sched.OK {
		task.Reason = cronJoinNote(task.Reason, sched.Reason)
		task.Hint = "请到「计划任务」页手工新建该任务，周期按原面板的「" + sched.Label + "」重设"
	}
	if status, ok := row.col("status"); ok {
		task.Enabled = strings.TrimSpace(status) != "0"
	}
	echo, hasEcho := row.col("echo")
	save, hasSave := row.col("save")
	switch {
	case hasEcho && strings.TrimSpace(echo) == "1":
		task.LogPolicy = "source_logs_output"
		task.LogNote = "宝塔会记录该任务的输出日志；迁移后由 cron 插件包装执行并写逐任务执行日志（比原来更容易查）"
	case hasEcho && strings.TrimSpace(echo) == "0":
		task.LogPolicy = "source_discards_output"
		task.LogNote = "宝塔不记录该任务的输出；迁移后 cron 插件默认会包装并记录执行结果（如需保持不记录，请导入后改成原始命令）"
	default:
		task.LogPolicy = "unknown"
		task.LogNote = "源面板没有记录日志开关；迁移后 cron 插件会写逐任务执行日志"
	}
	if hasSave {
		if n, ok := cronDigits(save); ok && n > 0 {
			task.LogNote = cronJoinNote(task.LogNote, fmt.Sprintf("宝塔侧保留 %d 份历史（备份类任务），Kore 的执行记录保留口径见 cron 页", n))
		}
	}
}

// normalizeOnePanelCronTask 映射 1Panel 的 cron 任务行。
//
// 读到的列：name / type / spec / command / status / in_container / retain_copies / script_id。
func normalizeOnePanelCronTask(task *cronImportTask, row cronSQLiteRow, rowid int64) {
	name, _ := row.col("name")
	task.Name = strings.TrimSpace(name)
	if task.Name == "" {
		task.Name = fmt.Sprintf("1Panel 任务 %d", rowid)
	}
	spec, _ := row.col("spec")
	sched := mapOnePanelSchedule(spec)
	task.Schedule, task.ScheduleText = sched.Expr, sched.Label
	task.ScheduleNote = sched.Note
	if !sched.OK {
		task.Reason = cronJoinNote(task.Reason, sched.Reason)
		task.Hint = "请到「计划任务」页手工新建该任务，周期按「" + sched.Label + "」重设"
	}
	command, _ := row.col("command")
	task.Command = strings.TrimSpace(command)
	if task.Command == "" {
		if scriptID, ok := row.col("script_id"); ok && scriptID != "" && scriptID != "0" {
			task.Reason = cronJoinNote(task.Reason,
				"1Panel 把这任务的命令存在脚本文件里（script_id="+scriptID+"），配置表里没有命令正文")
			task.Hint = "到 1Panel 的脚本管理里复制该脚本内容，保存成本机文件后用单行命令建任务"
		}
	}
	typ, _ := row.col("type")
	if kind := strings.ToLower(strings.TrimSpace(typ)); kind != "" && kind != "shell" && kind != "curl" {
		task.Reason = cronJoinNote(task.Reason,
			"1Panel 的「"+strings.TrimSpace(typ)+"」任务由 1Panel 自己执行（不是普通命令），cron 插件无法原样迁移")
		task.Hint = "这类任务需要在 Kore 里用等效的插件方法或脚本重建"
	}
	if inContainer, ok := row.col("in_container"); ok {
		if v := strings.ToLower(strings.TrimSpace(inContainer)); v == "1" || v == "true" {
			task.Reason = cronJoinNote(task.Reason, "该任务在容器内执行（in_container=true），命令依赖 1Panel 的容器环境")
			task.Hint = "请在本机用 docker exec 形式重写命令后再建任务"
		}
	}
	if status, ok := row.col("status"); ok {
		switch strings.ToLower(strings.TrimSpace(status)) {
		case "0", "false", "disable", "disabled", "stopped":
			task.Enabled = false
		}
	}
	if retain, ok := row.col("retain_copies"); ok {
		if n, okN := cronDigits(retain); okN && n > 0 {
			task.LogPolicy = "source_retains_" + strconv.Itoa(n)
			task.LogNote = fmt.Sprintf("1Panel 侧保留 %d 份执行历史；Kore 的执行记录保留口径见 cron 页", n)
		}
	}
	if task.LogPolicy == "" {
		task.LogPolicy = "unknown"
		task.LogNote = "源面板没有记录日志策略；迁移后 cron 插件会写逐任务执行日志"
	}
}

// cronJoinNote 用中文分号拼接两段说明（任一段为空则返回另一段）。
func cronJoinNote(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "":
		return a
	}
	return a + "；" + b
}

// cronCommandRisks 给命令打风险标签：只标注，不改写命令、不读取其中的口令值。
func cronCommandRisks(command string) []string {
	lower := strings.ToLower(command)
	if lower == "" {
		return nil
	}
	var out []string
	secretHints := []string{"password=", "passwd=", "mysql_pwd", "rediscli_auth", "token=", "secret=", "authorization:", "-p="}
	hitSecret := false
	for _, hint := range secretHints {
		if strings.Contains(lower, hint) {
			hitSecret = true
			break
		}
	}
	if !hitSecret && strings.Contains(lower, "mysql") && strings.Contains(command, " -p") {
		hitSecret = true
	}
	if hitSecret {
		out = append(out, "命令里疑似带口令/令牌参数：本页只原样展示（不改写、不读取其值）；导入后建议改成从环境变量读取，避免明文留在 crontab 里")
	}
	if strings.Contains(command, "/www/server") {
		out = append(out, "命令引用了宝塔目录（/www/server/...）：如果本机没装宝塔，这些路径/脚本可能不存在，导入后请先确认")
	}
	if strings.Contains(command, "/opt/1panel") {
		out = append(out, "命令引用了 1Panel 目录（/opt/1panel/...）：迁移后这些路径可能不存在，导入后请先确认")
	}
	if strings.Contains(lower, "docker ") {
		out = append(out, "命令依赖 docker：执行前请确认容器还在、容器名没变")
	}
	if strings.Contains(command, ">>") || strings.Contains(command, "> /") {
		out = append(out, "命令会写文件（含重定向）：导入后请确认目标目录存在且当前执行账号有写权限")
	}
	return out
}

// ── 插件方法：计划任务迁移解析 ────────────────────────────────────────────

// cronImportPanelDef 是本插件负责的源面板任务表（路径探测由内核做，表名属于业务语义）。
type cronImportPanelDef struct {
	ID     string
	Label  string
	Tables []string
}

var cronImportPanelDefs = []cronImportPanelDef{
	{ID: "bt", Label: "宝塔面板", Tables: []string{"crontab"}},
	{ID: "1panel", Label: "1Panel", Tables: []string{"cronjobs", "crons", "cron_jobs", "cronjob"}},
}

// importCronParseParams 是 cron.import.parse 的入参（内核读到的源库字节）。
type importCronParseParams struct {
	Panel        string `json:"panel"`
	SourceDB     string `json:"source_db"`
	SQLiteBase64 string `json:"sqlite_base64"`
}

// importCronParseResult 是 cron.import.parse 的结果。
type importCronParseResult struct {
	Found    bool             `json:"found"`
	Table    string           `json:"table"`
	Tasks    []cronImportTask `json:"tasks"`
	Warnings []string         `json:"warnings"`
	Note     string           `json:"note"`
	Partial  bool             `json:"partial"`
}

// importCronParseHandler 解析内核传来的面板任务库字节，产出规范化任务。
func importCronParseHandler(raw json.RawMessage) (any, *pluginapi.Error) {
	var p importCronParseParams
	if len(raw) != 0 && string(raw) != "null" {
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, methodError(pluginapi.E_INVALID, "params 解析失败: "+err.Error())
		}
	}
	def, ok := cronImportPanelDefOf(p.Panel)
	if !ok {
		return nil, methodError(pluginapi.E_INVALID, "不支持的面板类型: "+p.Panel)
	}
	data, err := base64.StdEncoding.DecodeString(p.SQLiteBase64)
	if err != nil {
		return nil, methodError(pluginapi.E_INVALID, "源库内容不是合法的 base64: "+err.Error())
	}
	db, err := openCronReadSQLiteBytes(data)
	if err != nil {
		return nil, methodError(pluginapi.E_INVALID, err.Error())
	}
	defer db.Close()

	result := importCronParseResult{Tasks: []cronImportTask{}, Warnings: []string{}}
	table, tableName := findCronImportTable(db, def)
	if table.Root == 0 {
		result.Note = fmt.Sprintf("%s 里没有任务表（尝试过 %s）", p.SourceDB, strings.Join(def.Tables, " / "))
		return result, nil
	}
	result.Found = true
	result.Table = tableName
	_, readErr := db.readRows(table, func(rowid int64, row cronSQLiteRow) {
		if len(result.Tasks) >= cronImportMaxTasks {
			result.Partial = true
			return
		}
		result.Tasks = append(result.Tasks, normalizeCronImportRow(def, tableName, p.SourceDB, rowid, row))
	})
	if readErr != nil {
		result.Warnings = append(result.Warnings, "遍历任务表时遇到损坏记录："+readErr.Error())
		result.Partial = true
	}
	if result.Partial && len(result.Tasks) >= cronImportMaxTasks {
		result.Warnings = append(result.Warnings,
			fmt.Sprintf("任务超过 %d 条，本次只解析前 %d 条；请分开迁移", cronImportMaxTasks, cronImportMaxTasks))
	}
	result.Note = fmt.Sprintf("从 %s 的 %s 表读到任务；全部只读解析，源面板未被改动。", p.SourceDB, tableName)
	if len(result.Tasks) == 0 {
		result.Note = fmt.Sprintf("%s 的 %s 表里没有任务。", p.SourceDB, tableName)
	}
	sortCronImportTasks(result.Tasks)
	return result, nil
}

// findCronImportTable 在候选表名里找第一张存在的任务表。
func findCronImportTable(db *cronReadSQLite, def cronImportPanelDef) (cronSQLiteTable, string) {
	for _, name := range def.Tables {
		if table, err := db.findTable(name); err == nil {
			return table, name
		}
	}
	return cronSQLiteTable{}, ""
}

// cronImportPanelDefOf 按面板 id 取任务表定义。
func cronImportPanelDefOf(id string) (cronImportPanelDef, bool) {
	for _, def := range cronImportPanelDefs {
		if def.ID == id {
			return def, true
		}
	}
	return cronImportPanelDef{}, false
}
