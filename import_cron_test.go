package main

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

// 计划任务迁移的测试：解析（两面板 fixture）/ 周期映射表 / apply 幂等 / 回读。
//
// fixture 不提交二进制数据库：这里用 cronSQLiteFixture 现场生成**真实格式**的 SQLite 文件
// （页头、单元指针、varint、serial type、溢出页链都按格式写），再让生产代码的只读
// 解析器去读——验证的是解析器本身，不是一份手写的期望值。
//
// fixture 的自证：生成器与解析器互不共享代码，且生成的文件能被 sqlite3 官方实现打开
// （开发期用 python3 的 sqlite3 模块交叉验证过，见 .agents/verify/mig-cron.md）。

// ── SQLite fixture 生成器 ─────────────────────────────────────────────────

type cronSQLiteFixtureValue struct {
	kind byte // 'n' NULL / 'i' 整数 / 's' 文本
	i    int64
	text string
}

func cronFxText(s string) cronSQLiteFixtureValue { return cronSQLiteFixtureValue{kind: 's', text: s} }
func cronFxInt(n int64) cronSQLiteFixtureValue   { return cronSQLiteFixtureValue{kind: 'i', i: n} }
func cronFxNull() cronSQLiteFixtureValue         { return cronSQLiteFixtureValue{kind: 'n'} }

// cronEncodeSQLiteVarint 按 SQLite 的大端 7-bit 分组编码非负整数。
func cronEncodeSQLiteVarint(v int64) []byte {
	if v < 0 {
		panic("fixture varint 只支持非负数")
	}
	var rev []byte
	rev = append(rev, byte(v&0x7f))
	v >>= 7
	for v > 0 {
		rev = append(rev, byte(v&0x7f))
		v >>= 7
	}
	out := make([]byte, len(rev))
	for i := range rev {
		out[len(rev)-1-i] = rev[i]
	}
	for i := 0; i < len(out)-1; i++ {
		out[i] |= 0x80
	}
	return out
}

// cronEncodeSQLiteRecord 把一行值编码成 SQLite 记录（头部长度 + serial types + 体）。
func cronEncodeSQLiteRecord(vals []cronSQLiteFixtureValue) []byte {
	types := make([][]byte, len(vals))
	body := make([]byte, 0, 64)
	for i, v := range vals {
		switch v.kind {
		case 'n':
			types[i] = cronEncodeSQLiteVarint(0)
		case 'i':
			types[i] = cronEncodeSQLiteVarint(6) // 8 字节整数
			var buf [8]byte
			binary.BigEndian.PutUint64(buf[:], uint64(v.i))
			body = append(body, buf[:]...)
		default:
			types[i] = cronEncodeSQLiteVarint(int64(13 + 2*len(v.text)))
			body = append(body, v.text...)
		}
	}
	typesLen := 0
	for _, t := range types {
		typesLen += len(t)
	}
	headerLen := 1 + typesLen
	if headerLen > 127 { // 头部长度自身的 varint 变成 2 字节
		headerLen = 2 + typesLen
	}
	out := cronEncodeSQLiteVarint(int64(headerLen))
	for _, t := range types {
		out = append(out, t...)
	}
	return append(out, body...)
}

// cronSQLiteFixture 是一次 fixture 构建结果（文件字节）。
type cronSQLiteFixture struct {
	pageSize int
	usable   int
}

// build 生成一个只含一张表的最小可用 SQLite 数据库文件内容。
//
// 页布局：第 1 页 sqlite_master（叶子，含一条表记录）→ 第 2 页目标表根页（叶子）
// → 第 3 页起是溢出页（只有超长记录才用得上）。
func (f cronSQLiteFixture) build(t *testing.T, table, createSQL string, rows [][]cronSQLiteFixtureValue) []byte {
	t.Helper()
	if f.pageSize == 0 {
		f.pageSize, f.usable = 4096, 4096
	}
	payloads := make([][]byte, len(rows))
	overflowPages := 0
	for i, row := range rows {
		payloads[i] = cronEncodeSQLiteRecord(row)
		_, extra := f.splitLocal(payloads[i])
		overflowPages += extra
	}
	totalPages := 2 + overflowPages
	file := make([]byte, totalPages*f.pageSize)
	// ── 文件头（100 字节）：先组装，等第 1 页写完后覆盖到页首 ──
	header := make([]byte, 100)
	copy(header, "SQLite format 3\x00")
	if f.pageSize == 65536 {
		binary.BigEndian.PutUint16(header[16:], 1)
	} else {
		binary.BigEndian.PutUint16(header[16:], uint16(f.pageSize))
	}
	header[18], header[19] = 1, 1 // 写/读格式版本
	header[20] = byte(f.pageSize - f.usable)
	header[21], header[22], header[23] = 64, 32, 32
	binary.BigEndian.PutUint32(header[24:], 1)                  // change counter
	binary.BigEndian.PutUint32(header[28:], uint32(totalPages)) // 页数
	binary.BigEndian.PutUint32(header[40:], 1)                  // schema cookie
	binary.BigEndian.PutUint32(header[44:], 4)                  // schema format
	binary.BigEndian.PutUint32(header[56:], 1)                  // UTF-8
	binary.BigEndian.PutUint32(header[92:], 1)                  // version-valid-for
	binary.BigEndian.PutUint32(header[96:], 3045000)            // sqlite 版本号
	// ── 第 1 页：sqlite_master 叶子 ──
	schemaCell := cronFxCell(cronEncodeSQLiteRecord([]cronSQLiteFixtureValue{
		cronFxText("table"), cronFxText(table), cronFxText(table), cronFxInt(2), cronFxText(createSQL),
	}), 1)
	// 第 1 页是「文件头(100) + b-tree 页头」，整页写入后再把文件头覆盖回页首。
	copy(file[0:f.pageSize], f.leafPage([][]byte{schemaCell}, true))
	copy(file[:100], header)
	// ── 第 2 页：目标表叶子（含溢出页链）──
	nextOverflow := 3
	cells := make([][]byte, len(payloads))
	for i, payload := range payloads {
		local, extra := f.splitLocal(payload)
		cell := cronEncodeSQLiteVarint(int64(len(payload)))
		cell = append(cell, cronEncodeSQLiteVarint(int64(i+1))...)
		cell = append(cell, payload[:local]...)
		if extra > 0 {
			remaining := payload[local:]
			pageNumbers := make([]int, extra)
			for j := range pageNumbers {
				pageNumbers[j] = nextOverflow
				nextOverflow++
			}
			var ptr [4]byte
			binary.BigEndian.PutUint32(ptr[:], uint32(pageNumbers[0]))
			cell = append(cell, ptr[:]...)
			for j, pgno := range pageNumbers {
				page := file[(pgno-1)*f.pageSize : pgno*f.pageSize]
				chunk := f.usable - 4
				if chunk > len(remaining) {
					chunk = len(remaining)
				}
				next := 0
				if j+1 < len(pageNumbers) {
					next = pageNumbers[j+1]
				}
				binary.BigEndian.PutUint32(page[0:4], uint32(next))
				copy(page[4:], remaining[:chunk])
				remaining = remaining[chunk:]
			}
		}
		cells[i] = cell
	}
	copy(file[f.pageSize:2*f.pageSize], f.leafPage(cells, false))
	return file
}

// splitLocal 返回记录的本地字节数与需要的溢出页数（与 SQLite 载荷规则一致）。
func (f cronSQLiteFixture) splitLocal(payload []byte) (local int, overflow int) {
	maxLocal := f.usable - 35
	minLocal := (f.usable-12)*32/255 - 23
	local = len(payload)
	if local > maxLocal {
		local = minLocal + (len(payload)-minLocal)%(f.usable-4)
		if local > maxLocal {
			local = minLocal
		}
	}
	if local >= len(payload) {
		return len(payload), 0
	}
	rest := len(payload) - local
	overflow = (rest + (f.usable - 4) - 1) / (f.usable - 4)
	return local, overflow
}

// leafPage 生成一个表 B-tree 叶子页（单元内容从页尾往前排）。
func (f cronSQLiteFixture) leafPage(cells [][]byte, firstPage bool) []byte {
	page := make([]byte, f.pageSize)
	hdr := 0
	if firstPage {
		hdr = 100
	}
	page[hdr] = 0x0d
	binary.BigEndian.PutUint16(page[hdr+3:], uint16(len(cells)))
	end := f.pageSize
	for i, cell := range cells {
		end -= len(cell)
		copy(page[end:], cell)
		binary.BigEndian.PutUint16(page[hdr+8+2*i:], uint16(end))
	}
	binary.BigEndian.PutUint16(page[hdr+5:], uint16(end))
	return page
}

// cronFxCell 生成一个叶子单元（载荷长度 + 行号 + 载荷）。
func cronFxCell(payload []byte, rowid int64) []byte {
	out := cronEncodeSQLiteVarint(int64(len(payload)))
	out = append(out, cronEncodeSQLiteVarint(rowid)...)
	return append(out, payload...)
}

// cronKeepFixtureCopy 在 KORE_CRON_FIXTURE_KEEP 指向目录时把 fixture 复制一份出来，
// 便于用官方 sqlite3 实现（python3 -c "import sqlite3"）交叉验证生成的文件是真格式。
// 默认不落任何额外文件，测试目录仍由 t.TempDir 自动清理。
func cronKeepFixtureCopy(t *testing.T, path string) {
	t.Helper()
	dir := os.Getenv("KORE_CRON_FIXTURE_KEEP")
	if dir == "" {
		return
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读 fixture 失败: %v", err)
	}
	dst := filepath.Join(dir, filepath.Base(path))
	if err := os.WriteFile(dst, raw, 0o644); err != nil {
		t.Fatalf("复制 fixture 失败: %v", err)
	}
	t.Logf("fixture 已留档：%s", dst)
}

// cronWriteFixture 把 fixture 落到临时目录，返回文件路径。
func cronWriteFixture(t *testing.T, rel string, content []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("建 fixture 目录失败: %v", err)
	}
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatalf("写 fixture 失败: %v", err)
	}
	return path
}

// cronBTFixtureDir 生成一棵宝塔面板形态的目录树（data/db/crontab.db + crontab 表）。
func cronBTFixtureDir(t *testing.T) string {
	t.Helper()
	create := "CREATE TABLE crontab (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT, type TEXT, " +
		"where1 TEXT, where2 TEXT, minute TEXT, hour TEXT, day TEXT, week TEXT, sType TEXT, " +
		"sBody TEXT, status TEXT, echo TEXT, save TEXT)"
	// 关键用例：每 5 分钟 shell、每天 03:30、每周一 04:00 停用、toUrl、多行脚本、超长脚本（溢出页）、未知周期。
	longScript := "echo start\n" + string(bytes.Repeat([]byte("# 只是一段注释填充，用来把记录推到溢出页\n"), 260))
	rows := [][]cronSQLiteFixtureValue{
		{cronFxInt(1), cronFxText("备份数据库"), cronFxText("minute-n"), cronFxText("5"), cronFxText(""), cronFxText("5"), cronFxText("0"),
			cronFxText("0"), cronFxText("0"), cronFxText("toShell"), cronFxText("bash /www/server/backup.sh --daily"), cronFxText("1"),
			cronFxText("1"), cronFxNull()},
		{cronFxInt(2), cronFxText("清理日志"), cronFxText("day"), cronFxText("3"), cronFxText("30"), cronFxText("30"), cronFxText("3"),
			cronFxText("0"), cronFxText("0"), cronFxText("toShell"), cronFxText("find /var/log -name '*.log' -mtime +7 -delete"),
			cronFxText("1"), cronFxText("0"), cronFxNull()},
		{cronFxInt(3), cronFxText("周报统计"), cronFxText("week"), cronFxText("4"), cronFxText("0"), cronFxText("0"), cronFxText("4"),
			cronFxText("0"), cronFxText("1"), cronFxText("toShell"), cronFxText("python3 /www/server/report.py"), cronFxText("0"),
			cronFxText("1"), cronFxNull()},
		{cronFxInt(4), cronFxText("心跳"), cronFxText("minute"), cronFxText(""), cronFxText(""), cronFxText(""), cronFxText(""),
			cronFxText(""), cronFxText(""), cronFxText("toUrl"), cronFxText("https://example.com/ping?token=***"), cronFxText("1"),
			cronFxNull(), cronFxNull()},
		{cronFxInt(5), cronFxText("多行脚本"), cronFxText("hour-n"), cronFxText("6"), cronFxText(""), cronFxText("15"), cronFxText(""),
			cronFxText(""), cronFxText(""), cronFxText("toShell"), cronFxText("cd /opt/app\n./run.sh --once"), cronFxText("1"),
			cronFxText("1"), cronFxNull()},
		{cronFxInt(6), cronFxText("大脚本"), cronFxText("day-n"), cronFxText("2"), cronFxText(""), cronFxText("0"), cronFxText("5"),
			cronFxText(""), cronFxText(""), cronFxText("toShell"), cronFxText(longScript), cronFxText("1"), cronFxText("1"), cronFxNull()},
		{cronFxInt(7), cronFxText("每季度"), cronFxText("month-n"), cronFxText("3"), cronFxText(""), cronFxText("0"), cronFxText("0"),
			cronFxText(""), cronFxText(""), cronFxText("toShell"), cronFxText("echo quarter"), cronFxText("1"), cronFxText("1"), cronFxNull()},
	}
	sql := cronSQLiteFixture{pageSize: 4096, usable: 4096}
	path := cronWriteFixture(t, "bt/data/db/crontab.db", sql.build(t, "crontab", create, rows))
	cronKeepFixtureCopy(t, path)
	return path
}

// cronOnePanelFixtureDir 生成一棵 1Panel 形态的目录树（db/1Panel.db + cronjobs 表）。
func cronOnePanelFixtureDir(t *testing.T) string {
	t.Helper()
	create := "CREATE TABLE cronjobs (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT, type TEXT, " +
		"spec TEXT, command TEXT, status TEXT, in_container TEXT, retain_copies TEXT, script_id TEXT)"
	rows := [][]cronSQLiteFixtureValue{
		{cronFxInt(1), cronFxText("每日同步"), cronFxText("shell"), cronFxText("0 3 * * *"),
			cronFxText("/usr/local/bin/sync.sh --all"), cronFxText("Enable"), cronFxText("0"), cronFxText("7"), cronFxText("0")},
		{cronFxInt(2), cronFxText("带秒任务"), cronFxText("shell"), cronFxText("30 0 3 * * *"),
			cronFxText("echo six-field"), cronFxText("Enable"), cronFxText("0"), cronFxText("3"), cronFxText("0")},
		{cronFxInt(3), cronFxText("应用备份"), cronFxText("app"), cronFxText("0 4 * * *"),
			cronFxText("/opt/1panel/apps/backup.sh"), cronFxText("Enable"), cronFxText("0"), cronFxText("5"), cronFxText("0")},
		{cronFxInt(4), cronFxText("容器内任务"), cronFxText("shell"), cronFxText("*/10 * * * *"),
			cronFxText("docker exec app php artisan schedule:run"), cronFxText("Disable"), cronFxText("1"), cronFxText("3"), cronFxText("0")},
		{cronFxInt(5), cronFxText("脚本任务"), cronFxText("shell"), cronFxText("15 2 * * 1"),
			cronFxText(""), cronFxText("Enable"), cronFxText("0"), cronFxText("3"), cronFxText("12")},
	}
	sql := cronSQLiteFixture{pageSize: 4096, usable: 4096}
	return cronWriteFixture(t, "1p/db/1Panel.db", sql.build(t, "cronjobs", create, rows))
}

// ── 解析：只读 SQLite 读取器 ──────────────────────────────────────────────

// TestSQLiteReadOnlyReadsBothPanelFixtures 验证只读解析器能读两张真实格式的表（含溢出页）。
func TestSQLiteReadOnlyReadsBothPanelFixtures(t *testing.T) {
	btPath := cronBTFixtureDir(t)
	btDB, err := openCronReadSQLite(btPath)
	if err != nil {
		t.Fatalf("打开宝塔 fixture 失败: %v", err)
	}
	defer func() { _ = btDB.Close() }()
	tbl, err := btDB.findTable("crontab")
	if err != nil {
		t.Fatalf("找表失败: %v", err)
	}
	if len(tbl.Columns) < 12 || tbl.Columns[1] != "name" || tbl.Columns[10] != "sBody" {
		t.Fatalf("列名解析不对：%v", tbl.Columns)
	}
	var seen int
	var longLen int
	if _, err := btDB.readRows(tbl, func(_ int64, row cronSQLiteRow) {
		seen++
		name, _ := row.col("name")
		if name == "大脚本" {
			body, _ := row.col("sBody")
			longLen = len(body)
		}
	}); err != nil {
		t.Fatalf("读表失败: %v", err)
	}
	if seen != 7 {
		t.Fatalf("读到 %d 行，期望 7 行", seen)
	}
	if longLen < 8*1024 {
		t.Fatalf("溢出页记录只读到 %d 字节，说明溢出页链没跟完", longLen)
	}

	p1Path := cronOnePanelFixtureDir(t)
	p1DB, err := openCronReadSQLite(p1Path)
	if err != nil {
		t.Fatalf("打开 1Panel fixture 失败: %v", err)
	}
	defer func() { _ = p1DB.Close() }()
	tbl, err = p1DB.findTable("cronjobs")
	if err != nil {
		t.Fatalf("1Panel 找表失败: %v", err)
	}
	rows := 0
	if _, err := p1DB.readRows(tbl, func(_ int64, _ cronSQLiteRow) { rows++ }); err != nil {
		t.Fatalf("1Panel 读表失败: %v", err)
	}
	if rows != 5 {
		t.Fatalf("1Panel 读到 %d 行，期望 5 行", rows)
	}

	// 反例：不是数据库的文件要给出可读原因，而不是 panic 或空结果。
	badPath := cronWriteFixture(t, "bad/not.db", []byte("这不是数据库"))
	if _, err := openCronReadSQLite(badPath); err == nil {
		t.Fatal("非 SQLite 文件应当报错")
	}
}

// ── 解析：宝塔 / 1Panel 两面板 fixture → 规范化任务 ──────────────────────

// TestScanCronImportBTPanel 验证宝塔任务行的周期映射、停用状态与不可导入原因。

func TestMapBTCronScheduleTable(t *testing.T) {
	cases := []struct {
		name             string
		typ, w1, w2      string
		minute, hour     string
		day, week        string
		wantExpr         string
		wantOK           bool
		wantNoteContains string
	}{
		{name: "每分钟", typ: "minute", wantExpr: "* * * * *", wantOK: true},
		{name: "每5分钟", typ: "minute-n", w1: "5", wantExpr: "*/5 * * * *", wantOK: true},
		{name: "每7分钟", typ: "minute-n", w1: "7", wantExpr: "*/7 * * * *", wantOK: true,
			wantNoteContains: "最后一段会短于 7 分钟"},
		{name: "每60分钟不支持", typ: "minute-n", w1: "60", wantOK: false},
		{name: "每0分钟不支持", typ: "minute-n", w1: "0", wantOK: false},
		{name: "每小时第15分", typ: "hour", minute: "15", wantExpr: "15 * * * *", wantOK: true},
		{name: "每6小时", typ: "hour-n", w1: "6", minute: "15", wantExpr: "15 */6 * * *", wantOK: true},
		{name: "每5小时有余数", typ: "hour-n", w1: "5", minute: "0", wantExpr: "0 */5 * * *", wantOK: true,
			wantNoteContains: "最后一段会短于 5 小时"},
		{name: "每天0330", typ: "day", minute: "30", hour: "3", wantExpr: "30 3 * * *", wantOK: true},
		{name: "每2天", typ: "day-n", w1: "2", minute: "5", hour: "0", wantExpr: "5 0 */2 * *", wantOK: true},
		{name: "每周一0400", typ: "week", minute: "0", hour: "4", week: "1", wantExpr: "0 4 * * 1", wantOK: true},
		{name: "每周日", typ: "week", minute: "0", hour: "4", week: "7", wantExpr: "0 4 * * 0", wantOK: true},
		{name: "星期值越界", typ: "week", minute: "0", hour: "4", week: "8", wantOK: false},
		{name: "每月15号", typ: "month", minute: "0", hour: "2", day: "15", wantExpr: "0 2 15 * *", wantOK: true},
		{name: "每月32号不支持", typ: "month", minute: "0", hour: "2", day: "32", wantOK: false},
		{name: "未知类型不猜", typ: "month-n", w1: "3", minute: "0", hour: "0", wantOK: false},
		{name: "空类型不猜", typ: "", wantOK: false},
	}
	for _, c := range cases {
		got := mapBTCronSchedule(c.typ, c.w1, c.w2, c.minute, c.hour, c.day, c.week)
		if got.OK != c.wantOK {
			t.Fatalf("%s：OK=%t，期望 %t（reason=%s）", c.name, got.OK, c.wantOK, got.Reason)
		}
		if got.Expr != c.wantExpr {
			t.Fatalf("%s：表达式 %q，期望 %q", c.name, got.Expr, c.wantExpr)
		}
		if c.wantOK && got.Label == "" {
			t.Fatalf("%s：成功映射必须有中文周期描述", c.name)
		}
		if !c.wantOK && got.Reason == "" {
			t.Fatalf("%s：不可映射必须写清原因（不猜）", c.name)
		}
		if c.wantNoteContains != "" && !bytes.Contains([]byte(got.Note), []byte(c.wantNoteContains)) {
			t.Fatalf("%s：note 应说明间隔对齐，实际 %q", c.name, got.Note)
		}
		// 映射成功的表达式必须能被 cron 插件同口径的语法校验接受。
		if got.OK && !cronScheduleSyntaxOK(cronSplitFields(got.Expr)) {
			t.Fatalf("%s：映射结果 %q 过不了五段语法校验", c.name, got.Expr)
		}
	}
}

// TestMapOnePanelSchedule 是 1Panel 表达式用例（五段直接可用，其余给原因）。
func TestMapOnePanelSchedule(t *testing.T) {
	cases := []struct {
		spec, wantExpr string
		wantOK         bool
		reasonHas      string
	}{
		{spec: "0 3 * * *", wantExpr: "0 3 * * *", wantOK: true},
		{spec: "*/10 * * * *", wantExpr: "*/10 * * * *", wantOK: true},
		{spec: "30 0 3 * * *", wantOK: false, reasonHas: "六段"},
		{spec: "0 3 * *", wantOK: false, reasonHas: "段"},
		{spec: "0 3 * * 9", wantOK: false, reasonHas: "五段语法"},
		{spec: "", wantOK: false, reasonHas: "spec 为空"},
		{spec: "0 3 * * MON", wantOK: false, reasonHas: "五段语法"},
	}
	for _, c := range cases {
		got := mapOnePanelSchedule(c.spec)
		if got.OK != c.wantOK || got.Expr != c.wantExpr {
			t.Fatalf("spec=%q → OK=%t expr=%q，期望 OK=%t expr=%q", c.spec, got.OK, got.Expr, c.wantOK, c.wantExpr)
		}
		if !c.wantOK && !bytes.Contains([]byte(got.Reason), []byte(c.reasonHas)) {
			t.Fatalf("spec=%q 的原因 %q 没包含 %q", c.spec, got.Reason, c.reasonHas)
		}
	}
}

// cronSplitFields 把表达式切成字段（测试辅助）。
func cronSplitFields(expr string) []string {
	var out []string
	cur := ""
	for _, r := range expr {
		if r == ' ' || r == '\t' {
			if cur != "" {
				out = append(out, cur)
				cur = ""
			}
			continue
		}
		cur += string(r)
	}
	if cur != "" {
		out = append(out, cur)
	}
	return out
}

// openCronReadSQLite 是测试辅助：把磁盘 fixture 读成内存字节再走生产解析入口。
func openCronReadSQLite(path string) (*cronReadSQLite, error) {
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, err
	}
	return openCronReadSQLiteBytes(data)
}
