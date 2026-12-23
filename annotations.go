// 审阅标注：.just-edit/ 下的持久化读写、增删改查接口、导出 JSON / Markdown。
//
// 数据安全与校验契约（「全修」第一批改动，语义以本注释为准）：
//   - 所有标注接口统一走 path 守卫：缺 path → 400 "missing ?path="，
//     穿越 / 非法 path 由 resolve 拦下 → 400（与 export/md 对同一个非法 path 给同一结论）；
//   - 标注文件读不动（坏 JSON / 权限等）一律 500 "annotations file unreadable: <err>"，
//     写操作（含整表覆盖 POST）绝不继续 saveAnnotations 覆写，防止「读不动被当成没有」再写回丢数据；
//   - update / delete 不凭空创建标注文件：文件不存在 → 404 "annotation not found" 且不落盘；
//     delete 只删第一条同 id（与 update「只改第一条」口径一致）；
//   - add 校验 type / status 枚举与 range 形状（只做形状：start/end 是前端 JS 的 UTF-16 码元下标，
//     与 Go 字节下标不等价，绝不按字节比对稿件正文），稿件本体必须存在（404），
//     显式给出的 id 查重（409），留空则生成 ann_<unixnano>；
//   - 整表覆盖（POST /api/annotations）必须显式携带 annotations 字段（缺失 / null → 400），
//     响应附 savedAt（标注文件 mtime 的 RFC3339Nano UTC，不存在则空串；自己写的时候会把 mtime
//     显式推到「比上一次更靠后」，Windows 上连续写入的 mtime 有概率一模一样，见 stampAfterWrite），
//     请求体可选 ifSavedAt 做乐观并发：与当前 savedAt 不一致 → 409，不带则行为不变；
//     「批次 1b」：整表覆盖对**每一条**按 add 同口径校验（type/status 枚举、range 形状、
//     空 id 生成、同一批 id 查重），任一条非法 → 400 且不写盘，文案带条目下标 annotations[i]；
//     校验通过后按规范化后的列表落盘（补好的 status / id 会写进去）——
//     这条才是前端 app.js 真正走的写路径（persistAnnotations 只调它）；
//   - export/json 与 export/md（「全修」批次 3 补齐）都只允许 GET，其它方法 → 405 "GET only"；
//     两者对「标注文件读不动」也是同一结论：500 + errAnnUnreadable，且 md 侧不写任何导出内容；
//   - 标注文件名用「可读转义 + 稳定散列」的无歧义编码（见 annotationFilePath）：`a/b.md` 与顶层
//     `a__b.md` 不再共用同一个标注文件。存量旧编码文件（/ 换成 __ 的老写法）读取时兜底命中并
//     记一行日志；任何一次成功写盘都落到新名字并把旧文件删掉（删失败只警告），
//     保证不会出现「读到旧文件、写新文件、两文件并存」的标注分叉；
//   - 写盘是原子的（同目录随机名临时文件 → Write → Close（查错）→ Chmod → Rename 覆盖）：
//     进程被杀 / 磁盘满不会留下半截 JSON —— 契约那头「坏 JSON 一律 500」的前提是写侧自己先别造半截文件；
//     mtime 水位仍由 stampAfterWrite 显式推进（rename 之后目标文件的 mtime 来自临时文件，
//     靠 Chtimes 兜住，连写 200 次的回归锁见 annotations_test.go）；
//   - 四个写接口（整表覆盖 / add / update / delete）都支持**可选** ifSavedAt 乐观并发：
//     对不上当前 savedAt → 409 同一句 errAnnConcurrent；不带该字段行为完全不变（向后兼容），
//     「还没有标注文件」时水位是空串，ifSavedAt:"" 与不带字段用指针区分；
//     校验位置都在「确认可以写」之前：整表覆盖 / add 排在读盘与内容校验之前，
//     update / delete 排在「标注文件不存在 → 404」门之后、read-modify-write 之前（保住 404 契约）；
//   - 带 JSON 请求体的标注接口统一过 http.MaxBytesReader（maxAnnotationBodyBytes 硬上限）：
//     超限 400（校验失败语义；与 upload multipart 的 413 "upload too large" 是两回事）。

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// errAnnUnreadable 是标注文件读不动时所有接口统一的错误文案前缀。
const errAnnUnreadable = "annotations file unreadable: "

// errAnnConcurrent 是 ifSavedAt 乐观并发对不上时所有写接口统一的 409 文案。
const errAnnConcurrent = "annotations changed concurrently, reload first"

// maxAnnotationBodyBytes 是标注接口 JSON 请求体的硬上限（8 MiB 量级，与 /api/file 64 MiB、
// /api/upload 32 MiB 同一风格；一篇稿件的全部标注远小于这个数，越界只能是异常输入）。
const maxAnnotationBodyBytes = 8 << 20

// validAnnTypes / validAnnStatuses 是标注 type / status 的白名单。
var (
	validAnnTypes    = []string{"comment", "highlight", "insert", "delete", "replace"}
	validAnnStatuses = []string{"open", "resolved"}
)

func validAnnType(t string) bool   { return containsStr(validAnnTypes, t) }
func validAnnStatus(s string) bool { return containsStr(validAnnStatuses, s) }

// ---------------- 标注文件命名（无歧义编码 + 旧编码兜底） ----------------

// annotationReadableMaxBytes 限制「可读前缀」的长度：整名最长约
// 64 + 1 + 8 + len(".annotations.json") ≈ 90 字符，超长稿件路径不会把 .just-edit 撑爆 MAX_PATH。
const annotationReadableMaxBytes = 64

// annotationNameUnsafe 是转义时必须换成 %XX 的 ASCII 字符：
// '/' 是目录分隔符；'<' '>' ':' '"' '\' '|' '?' '*' 在 Windows 上是非法文件名字符；
// '%' 是转义标记本身，不转义就没法可逆地区分 "a%2Fb" 和「真名叫 a%2Fb 的文件」。
const annotationNameUnsafe = `<>:"\|?*/`

// windowsReservedStems 是 Windows 保留名：文件名第一段（到第一个 '.' 为止，忽略大小写）撞上它们
// 就根本建不出文件（CON.anything 都建不出来），所以要转义掉第一个字节。
var windowsReservedStems = []string{
	"con", "prn", "aux", "nul",
	"com1", "com2", "com3", "com4", "com5", "com6", "com7", "com8", "com9",
	"lpt1", "lpt2", "lpt3", "lpt4", "lpt5", "lpt6", "lpt7", "lpt8", "lpt9",
}

// annotationPathKey 把 fileRel 归一成「身份串」：与 resolve 对路径的归一化保持一致
// （反斜杠按分隔符看 —— resolve 也是先把 \ 换成 / 再拼接，`a\b.md` 与 `a/b.md` 指向同一篇稿件）。
// 归一之后编码与哈希在 Windows / Linux 两侧对同一身份串给出**完全相同**的文件名。
func annotationPathKey(fileRel string) string {
	return strings.ReplaceAll(filepath.ToSlash(fileRel), "\\", "/")
}

// annotationReadableName 做可读优先的百分号转义：
//   - '/' → %2F（`a/b.md` → `a%2Fb.md`，一眼能看出是哪篇稿件，且与顶层 `a__b.md` 永不重名）；
//   - annotationNameUnsafe、空格与控制字符 → %XX；UTF-8 高位字节（中文稿件名）原样保留；
//   - '.' 原样保留（它在名字中间，永远轮不到「结尾点」那个坑 —— 名字结尾恒为 .annotations.json）。
//     这套转义可逆（% 自身已转义），未截断时「不同路径 → 不同前缀」是可证明的。
func annotationReadableName(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x80 || (c > 0x20 && c < 0x7f && c != '%' && strings.IndexByte(annotationNameUnsafe, c) < 0) {
			b.WriteByte(c)
			continue
		}
		fmt.Fprintf(&b, "%%%02X", c)
	}
	return b.String()
}

// annotationEscapeReservedStem 处理 Windows 保留名：转义结果的第一段（到第一个 '.' 为止）
// 忽略大小写命中保留名时，把第一个字节转成 %XX（`CON.md` → `%43ON.md`），名字立刻不再命中。
func annotationEscapeReservedStem(enc string) string {
	stem := enc
	if i := strings.IndexByte(stem, '.'); i >= 0 {
		stem = stem[:i]
	}
	if !containsStr(windowsReservedStems, strings.ToLower(stem)) {
		return enc
	}
	return fmt.Sprintf("%%%02X", enc[0]) + enc[1:]
}

// annotationTruncateReadable 把超长前缀截到 annotationReadableMaxBytes，绝不拦腰截断 %XX 序列
// （截完结尾不会剩下 "%" 或 "%X"），也绝不切进 UTF-8 多字节字符中间（半截字节序列在 Windows 上
// 连文件名都转换不出来，落盘会直接失败）。
func annotationTruncateReadable(enc string) string {
	if len(enc) <= annotationReadableMaxBytes {
		return enc
	}
	cut := annotationReadableMaxBytes
	if enc[cut-1] == '%' {
		cut--
	} else if enc[cut-2] == '%' {
		cut -= 2
	}
	// enc[cut] 是第一个被丢掉的字节：若它是 UTF-8 延续字节（10xxxxxx），说明边界把字符切开了，
	// 往左退到字符边界。
	for cut > 0 && enc[cut] >= 0x80 && enc[cut] < 0xC0 {
		cut--
	}
	return enc[:cut]
}

// annotationFileBase 生成标注文件名：`<可读转义（超长截断）>.<hash8>.annotations.json`。
// hash8 = sha256(小写化的身份串) 前 4 字节的十六进制（8 个字符）：
//   - 大小写不敏感的文件系统（Windows / macOS 卷）上 `A.md` 与 `a.md` 本来就是同一篇稿件，
//     哈希按小写算、前缀只差大小写 → 编码后在同一个卷上仍是**同一个**标注文件（本就不该有两个）；
//     大小写敏感的文件系统上前缀原样保留大小写，两个稿件各自独立；
//   - 前缀未截断（≤64 字节）时转义可逆，不同稿件路径必然不同名；前缀被截断的超长路径靠 hash8
//     区分（32 位，工程上碰撞概率可忽略，注释与测试都按这个口径钉死）。
func annotationFileBase(fileRel string) string {
	key := annotationPathKey(fileRel)
	sum := sha256.Sum256([]byte(strings.ToLower(key)))
	enc := annotationEscapeReservedStem(annotationReadableName(key))
	return annotationTruncateReadable(enc) + "." + hex.EncodeToString(sum[:4]) + ".annotations.json"
}

// annotationFilePath 计算标注文件的落盘路径（命名规则见 annotationFileBase；转义规则与 annPathFor 一致），
// 但**不创建** .just-edit 目录——存在性检查 / savedAt 这类只读路径不能有副作用；写路径走 annPathFor。
func annotationFilePath(fileRel string) string {
	return filepath.Join(filepath.Join(rootDir, ".just-edit"), annotationFileBase(fileRel))
}

// legacyAnnotationFilePath 是旧编码（把 / 换成 __）的标注文件路径：`a/b.md` 与顶层 `a__b.md`
// 会共用同一个文件（碰撞 bug，已由上面的新编码修掉）。本函数**只用于读兜底与迁移清理**，
// 写盘永远只用新名字；新名字在 ".annotations.json" 前恒有一段 ".<hash8>"，与旧名字可证不相等，
// 迁移删除不会误删刚写下去的新文件。
func legacyAnnotationFilePath(fileRel string) string {
	dir := filepath.Join(rootDir, ".just-edit")
	base := strings.ReplaceAll(filepath.ToSlash(fileRel), "/", "__")
	return filepath.Join(dir, base+".annotations.json")
}

// annotationReadPath 是读侧「现在该读哪个文件」的唯一入口：新名字存在用新名字；
// 否则旧编码存在就用旧名（记一行日志，下一次成功写盘会把它迁走并删掉旧文件）；
// 两个都不在盘上时返回新名字（调用方照常看到 NotExist）。
// 除 NotExist 之外的 stat 错误一律原样上抛 —— 绝不能把「读不动」当成「没有标注文件」
// （与「坏 JSON 一律 500、绝不覆写」是同一条安全契约）。
func annotationReadPath(fileRel string) (string, error) {
	p := annotationFilePath(fileRel)
	if _, err := os.Stat(p); err == nil {
		return p, nil
	} else if !os.IsNotExist(err) {
		return "", err
	}
	old := legacyAnnotationFilePath(fileRel)
	if _, err := os.Stat(old); err == nil {
		logWarnf("[api] 标注文件还是旧编码名（存量数据），将在下次写盘迁移到新名：%s", old)
		return old, nil
	} else if !os.IsNotExist(err) {
		return "", err
	}
	return p, nil
}

// annPathFor 返回标注文件路径并确保 .just-edit 目录存在（写路径用它）。
func annPathFor(fileRel string) (string, error) {
	p := annotationFilePath(fileRel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return "", err
	}
	return p, nil
}

// annotationFileExists 判断 fileRel 的标注文件是否已经存在（update / delete 用它实现
// 「文件不存在 → 404 不落盘，不凭空创建」）。新名与旧编码名任一在盘上都算存在（读的是同一份存量数据）。
// 只有 stat 本身出非 NotExist 的错误才返回 error。
func annotationFileExists(fileRel string) (bool, error) {
	p, err := annotationReadPath(fileRel)
	if err != nil {
		return false, err
	}
	if _, err := os.Stat(p); err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// annotationSavedAt 返回标注文件 mtime 的 RFC3339Nano（UTC），文件不存在 / stat 失败返回空串。
// 存量旧编码文件也算数（读其 mtime）—— 否则客户端拿 GET 回的水位回头做 ifSavedAt 会假 409。
// 它是并发水位：GET 与写操作都回传，写请求体可带 ifSavedAt，服务端对不上就 409。
// 用 Nano 而不是秒级 RFC3339：同一秒内的两次写入水位必须不同，否则并发检测会漏。
func annotationSavedAt(fileRel string) string {
	p, err := annotationReadPath(fileRel)
	if err != nil {
		return ""
	}
	info, err := os.Stat(p)
	if err != nil {
		return ""
	}
	return info.ModTime().UTC().Format(time.RFC3339Nano)
}

// annotationPathGuard 是所有标注接口统一的 path 守卫：缺 path → 400 "missing ?path="，
// resolve（穿越 / 非法）失败 → 400（文案与 export/md 一致）。
// ok=false 时错误响应已经写好，调用方必须直接 return。
func annotationPathGuard(w http.ResponseWriter, r *http.Request) (rel, abs string, ok bool) {
	rel = r.URL.Query().Get("path")
	if rel == "" {
		writeErr(w, http.StatusBadRequest, "missing ?path=")
		return "", "", false
	}
	abs, err := resolve(rel)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return "", "", false
	}
	return rel, abs, true
}

// annotationWithSavedAt 把标注本体与 savedAt 水位摊平成同一个 JSON 对象：
// 保持「add 的响应就是那条标注本身」的旧形状，只是新增 savedAt 键。
type annotationWithSavedAt struct {
	Annotation
	SavedAt string `json:"savedAt"`
}

// ifSavedAtMismatch 判定可选的 ifSavedAt 与当前水位是否对不上：
// 字段缺失（nil）永远放行（向后兼容，不带就保持现有行为）；给了就必须与当前 savedAt 精确相等。
// 「还没有标注文件」时 current 是空串 —— ifSavedAt:"" 与不带字段靠指针区分，两者语义不同。
func ifSavedAtMismatch(current string, ifSavedAt *string) bool {
	return ifSavedAt != nil && *ifSavedAt != current
}

// decodeAnnotationBody 是四个带 JSON 请求体的标注接口的统一解码入口：先用 http.MaxBytesReader
// 包住 r.Body（maxAnnotationBodyBytes 硬上限），异常大的请求体进不了 JSON 解码器就报错。
// 超限返回明确的 too large 文案（调用方按 400 处理：这是校验失败，与 upload multipart 的
// 413 "upload too large" 语义不同，状态码也不动现有口径）。
// emptyOK=true 供 delete 用：老客户端根本不带请求体，空体按「一个字段都没给」处理。
func decodeAnnotationBody(w http.ResponseWriter, r *http.Request, target any, emptyOK bool) error {
	body := r.Body
	if body == nil {
		body = http.NoBody
	}
	r.Body = http.MaxBytesReader(w, body, maxAnnotationBodyBytes)
	if err := json.NewDecoder(r.Body).Decode(target); err != nil {
		if emptyOK && errors.Is(err, io.EOF) {
			return nil
		}
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return errors.New(tooLargeText("annotations request body", maxAnnotationBodyBytes))
		}
		return err
	}
	return nil
}

func loadAnnotations(fileRel string) ([]Annotation, error) {
	if _, err := annPathFor(fileRel); err != nil {
		return nil, err
	}
	p, err := annotationReadPath(fileRel)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			return []Annotation{}, nil
		}
		return nil, err
	}
	// 容忍 BOM：标注文件常被 Windows 编辑器手工改过，开头带 EF BB BF 会让 json 解析失败。
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	var af annotationsFile
	if err := json.Unmarshal(data, &af); err != nil {
		return nil, err
	}
	if af.Annotations == nil {
		af.Annotations = []Annotation{}
	}
	return af.Annotations, nil
}

func saveAnnotations(fileRel string, list []Annotation) error {
	p, err := annPathFor(fileRel)
	if err != nil {
		return err
	}
	if list == nil {
		list = []Annotation{}
	}
	data, _ := json.MarshalIndent(annotationsFile{File: fileRel, Annotations: list}, "", "  ")
	prev := annotationSavedAt(fileRel) // 写之前的水位（旧编码存量文件也算数）：落盘后要确保它严格前进
	if err := writeFileAtomic(p, data); err != nil {
		logErrorf("[api] 标注写盘失败（%s）：%v", fileRel, err)
		return err
	}
	// 新名字已成功落盘：把旧编码文件删掉，绝不留下「新旧两份」导致标注分叉。
	removeLegacyAnnotationFile(fileRel)
	logDebugf("[api] 标注已写盘：%s（%d 条，%d B）", fileRel, len(list), len(data))
	if err := stampAfterWrite(p, prev); err != nil {
		// 数据已经写下去了，不能因为水位推不动就报保存失败；但要说一声：
		// 水位没能前进，意味着「别处改过」这类并发在这台机器上可能检测不到。
		// （rename 之后 p 的 mtime 是临时文件的，水位全靠这里的 Chtimes 钉住。）
		logWarnf("[api] 标注水位 mtime 推进失败（%s）：%v —— 并发检测可能变迟钝", fileRel, err)
	}
	return nil
}

// writeFileAtomic 原子落盘：同目录随机名临时文件 → Write → Close（查错，延迟写入错误要到 Close
// 才报得出来，磁盘满就是这么）→ Chmod 回 0644 → Rename 覆盖正式文件。
// 进程被杀 / 磁盘满都不会在正式路径上留下半截 JSON；任何一步失败都清掉临时文件、正式文件原样不动。
// 临时名走 CreateTemp 的随机后缀，并发写同一篇稿件不会争用同一个 xxx.tmp。
func writeFileAtomic(p string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(p), ".annotations-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	committed := false
	defer func() {
		if !committed {
			_ = tmp.Close() // 兜底再关一次；真实 Close 的错误已在主路径查过并返回
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, 0o644); err != nil { // CreateTemp 建出来是 0600，换名之前修回正式文件的权限
		return err
	}
	if err := os.Rename(tmpName, p); err != nil {
		return err
	}
	committed = true
	return nil
}

// removeLegacyAnnotationFile 在成功写入新编码名之后清理旧编码文件，确保迁移是「搬家」不是「复制」：
// 否则同一篇稿件的标注会在新旧两个文件里分叉。没有旧文件（正常情况）就安静返回；
// 删不掉只警告不报错——这份数据已经在新名字下落好了，本次保存不该因此失败。
func removeLegacyAnnotationFile(fileRel string) {
	old := legacyAnnotationFilePath(fileRel)
	if err := os.Remove(old); err != nil {
		if os.IsNotExist(err) {
			return
		}
		logWarnf("[api] 旧编码标注文件没删掉（新名已写好，两文件并存直到手工清理或下次写盘重试）：%s：%v", old, err)
		return
	}
	logDebugf("[api] 旧编码标注文件已迁移删除：%s → %s", old, annotationFilePath(fileRel))
}

// stampAfterWrite 把标注文件的 mtime 显式钉到 max(now, 上一次水位 + 1ms)。
//
// 为什么要自己动手：savedAt 水位就是标注文件的 mtime，而 Windows/NTFS 上「写完顺手更新的时间戳」
// 是惰性落盘的 —— 本机实测连续 3000 次 WriteFile + Stat，有 1303 次读到的 mtime 与上一次**一模一样**
// （Linux 上 0 次）。水位不前进，「别处改过」的乐观并发就检测不出来，
// 这个坑在 GitHub 的 Windows runner 上以用例红一次的形式出现过。
// 显式 Chtimes 之后 Stat 立刻能读到（两个平台都验过），所以写的人负责把水位推出去，读的人只管比大小。
func stampAfterWrite(p string, prev string) error {
	t := now()
	if prev != "" {
		if pt, err := time.Parse(time.RFC3339Nano, prev); err == nil {
			if cand := pt.Add(time.Millisecond); cand.After(t) {
				t = cand
			}
		}
	}
	return os.Chtimes(p, t, t)
}

// normalizeAnnotationList 按 add 的同一口径校验并**就地**规范化整表覆盖提交的列表：
//   - type ∈ validAnnTypes，否则 annotations[i]: invalid type: <v>；
//   - status 空 → 补 open；给了但不在 validAnnStatuses → annotations[i]: invalid status: <v>；
//   - range 形状：start >= 0 且 end > start，否则 annotations[i]: invalid range
//     （同样不按字节比对稿件正文：偏移是前端 JS 的 UTF-16 码元下标）；
//   - id 空 → 生成 ann_<unixnano>（与 add 一致，走本包 now()）；同一批里重复 →
//     annotations[i]: duplicate id: <v>。
//
// 任一条不合格即返回错误，调用方 400 且不写盘；通过时 list 里已补好 status / id，落盘的就是这一份。
func normalizeAnnotationList(list []Annotation) error {
	seen := make(map[string]bool, len(list))
	for i := range list {
		a := &list[i]
		if !validAnnType(a.Type) {
			return fmt.Errorf("annotations[%d]: invalid type: %s", i, a.Type)
		}
		if a.Status == "" {
			a.Status = "open"
		} else if !validAnnStatus(a.Status) {
			return fmt.Errorf("annotations[%d]: invalid status: %s", i, a.Status)
		}
		if a.Range.Start < 0 || a.Range.End <= a.Range.Start {
			return fmt.Errorf("annotations[%d]: invalid range", i)
		}
		if a.ID == "" {
			a.ID = fmt.Sprintf("ann_%d", now().UnixNano())
		}
		if seen[a.ID] {
			return fmt.Errorf("annotations[%d]: duplicate id: %s", i, a.ID)
		}
		seen[a.ID] = true
	}
	return nil
}

// GET /api/annotations?path=   读取全部标注（响应带 savedAt 水位）
// POST /api/annotations?path=  整体覆盖；必须显式带 annotations，可选 ifSavedAt 乐观并发，
// 顺序：path 守卫 → body 解析 → 必须有 annotations → ifSavedAt 水位 → 现有文件可读 → 逐条校验/规范化 → 落盘。
func handleAnnotations(w http.ResponseWriter, r *http.Request) {
	rel, _, ok := annotationPathGuard(w, r)
	if !ok {
		return
	}
	switch r.Method {
	case http.MethodGet:
		list, err := loadAnnotations(rel)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, errAnnUnreadable+err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"file":        rel,
			"annotations": list,
			"savedAt":     annotationSavedAt(rel),
		})
	case http.MethodPost:
		var body struct {
			Annotations *[]Annotation `json:"annotations"`
			IfSavedAt   *string       `json:"ifSavedAt"`
		}
		if err := decodeAnnotationBody(w, r, &body, false); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
			return
		}
		// 必须显式带 annotations：字段缺失 / null 都是 400，绝不允许「静默清表」。
		if body.Annotations == nil {
			writeErr(w, http.StatusBadRequest, "missing annotations field")
			return
		}
		current := annotationSavedAt(rel)
		if ifSavedAtMismatch(current, body.IfSavedAt) {
			writeErr(w, http.StatusConflict, errAnnConcurrent)
			return
		}
		// 先读一遍：读不动就 500，绝不覆写（旧的「list, _ :=」写法会把坏文件整个替换掉，丢数据）。
		if _, err := loadAnnotations(rel); err != nil {
			writeErr(w, http.StatusInternalServerError, errAnnUnreadable+err.Error())
			return
		}
		// 逐条校验 + 规范化（前端整表覆盖走的就是这条路，add 上的保护够不到这里）。
		// 任一条非法 → 400 且不写盘；通过时按补好 status / id 的列表落盘。
		if err := normalizeAnnotationList(*body.Annotations); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := saveAnnotations(rel, *body.Annotations); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":      true,
			"count":   len(*body.Annotations),
			"savedAt": annotationSavedAt(rel),
		})
	default:
		writeErr(w, http.StatusMethodNotAllowed, "GET/POST only")
	}
}

// POST /api/annotations/add?path=  新增单条
// 顺序：方法守卫 → path 守卫 → body 解析（8 MiB 硬上限）→ ifSavedAt 水位 → 字段校验 → 稿件存在性 →
// load → id 查重 → 落盘。请求体就是那条标注本身，可选带 ifSavedAt 键（不属于 Annotation 字段，
// 靠内嵌结构 + 指针区分「没带」与「带空串」）；不带时行为与旧版完全一致。
func handleAnnotationAdd(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	rel, abs, ok := annotationPathGuard(w, r)
	if !ok {
		return
	}
	var body struct {
		Annotation
		IfSavedAt *string `json:"ifSavedAt"`
	}
	if err := decodeAnnotationBody(w, r, &body, false); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	a := body.Annotation
	// 单条写也要并发水位（read-modify-write 竞态：两个标签页同改一篇，后写的会吞掉先写的改动）。
	// 校验放在「确认可以写」之前、与整表覆盖同一语义：对不上 → 409 同一句文案。
	if ifSavedAtMismatch(annotationSavedAt(rel), body.IfSavedAt) {
		writeErr(w, http.StatusConflict, errAnnConcurrent)
		return
	}
	if !validAnnType(a.Type) {
		writeErr(w, http.StatusBadRequest, "invalid type: "+a.Type)
		return
	}
	if a.Status == "" {
		a.Status = "open"
	} else if !validAnnStatus(a.Status) {
		writeErr(w, http.StatusBadRequest, "invalid status: "+a.Status)
		return
	}
	// range 只做形状校验（start >= 0 且 end > start）：偏移是前端 JS 的 UTF-16 码元下标，
	// Go 里按字节比对稿件正文对 CJK 必然错位，所以不比对文本内容。
	if a.Range.Start < 0 || a.Range.End <= a.Range.Start {
		writeErr(w, http.StatusBadRequest, "invalid range")
		return
	}
	if _, err := os.Stat(abs); err != nil {
		writeErr(w, http.StatusNotFound, "manuscript not found")
		return
	}
	list, err := loadAnnotations(rel)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, errAnnUnreadable+err.Error())
		return
	}
	if a.ID == "" {
		a.ID = fmt.Sprintf("ann_%d", now().UnixNano())
	} else {
		for i := range list {
			if list[i].ID == a.ID {
				writeErr(w, http.StatusConflict, "duplicate id")
				return
			}
		}
	}
	if a.CreatedAt.IsZero() {
		a.CreatedAt = now()
	}
	a.UpdatedAt = now()
	list = append(list, a)
	if err := saveAnnotations(rel, list); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, annotationWithSavedAt{Annotation: a, SavedAt: annotationSavedAt(rel)})
}

// POST /api/annotations/update?path=&id=  更新单条（只改第一条命中；可 patch type/author/note/status/range）
// 可选 ifSavedAt（Bug 3）：语义、文案、409 与整表覆盖一致；不带则行为不变（向后兼容）。
// 「标注文件不存在 → 404 且不凭空创建」排在 409 之前，保住这条既有契约；水位对不上一律 409 且不落盘。
func handleAnnotationUpdate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	rel, _, ok := annotationPathGuard(w, r)
	if !ok {
		return
	}
	id := r.URL.Query().Get("id")
	var patch struct {
		Type      *string `json:"type"`
		Author    *string `json:"author"`
		Note      *string `json:"note"`
		Status    *string `json:"status"`
		Range     *Range  `json:"range"`
		IfSavedAt *string `json:"ifSavedAt"`
	}
	if err := decodeAnnotationBody(w, r, &patch, false); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	// 提供的 type / status 按与 add 相同的枚举校验，非法 → 400 且不写盘。
	if patch.Type != nil && !validAnnType(*patch.Type) {
		writeErr(w, http.StatusBadRequest, "invalid type: "+*patch.Type)
		return
	}
	if patch.Status != nil && !validAnnStatus(*patch.Status) {
		writeErr(w, http.StatusBadRequest, "invalid status: "+*patch.Status)
		return
	}
	exists, err := annotationFileExists(rel)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !exists {
		// 不凭空创建：该稿件从来没有标注文件 → 404，且不落盘。
		writeErr(w, http.StatusNotFound, "annotation not found")
		return
	}
	// 可选并发水位：文件确实在了、确认可以写之前，对不上 → 409（与整表覆盖同一句文案）。
	// 放在 404 门之后是为了保住「不存在的稿件永远先 404、不凭空创建」这条既有契约。
	if ifSavedAtMismatch(annotationSavedAt(rel), patch.IfSavedAt) {
		writeErr(w, http.StatusConflict, errAnnConcurrent)
		return
	}
	list, err := loadAnnotations(rel)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, errAnnUnreadable+err.Error())
		return
	}
	idx := -1
	for i := range list {
		if list[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		writeErr(w, http.StatusNotFound, "annotation not found")
		return
	}
	if patch.Type != nil {
		list[idx].Type = *patch.Type
	}
	if patch.Author != nil {
		list[idx].Author = *patch.Author
	}
	if patch.Note != nil {
		list[idx].Note = *patch.Note
	}
	if patch.Status != nil {
		list[idx].Status = *patch.Status
	}
	if patch.Range != nil {
		list[idx].Range = *patch.Range
	}
	// created_at 不动，updated_at 刷新。
	list[idx].UpdatedAt = now()
	if err := saveAnnotations(rel, list); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"annotation": list[idx],
		"savedAt":    annotationSavedAt(rel),
	})
}

// POST /api/annotations/delete?path=&id=  删除单条（只删第一条同 id，与 update 口径一致）
// 可选 body `{"ifSavedAt":"…"}`（Bug 3）：语义与 update / 整表覆盖一致；不带 body（老客户端）
// 行为完全不变 —— 空请求体按「一个字段都没给」处理，不与「ifSavedAt:""」混淆（那是指针区分开的）。
func handleAnnotationDelete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	rel, _, ok := annotationPathGuard(w, r)
	if !ok {
		return
	}
	id := r.URL.Query().Get("id")
	var body struct {
		IfSavedAt *string `json:"ifSavedAt"`
	}
	if err := decodeAnnotationBody(w, r, &body, true); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	exists, err := annotationFileExists(rel)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !exists {
		// 旧实现对不存在的 path 会落一个空标注文件；新契约不凭空创建 → 404。
		writeErr(w, http.StatusNotFound, "annotation not found")
		return
	}
	// 可选并发水位：对不上 → 409，一字未删（与 update / 整表覆盖同一口径）。
	if ifSavedAtMismatch(annotationSavedAt(rel), body.IfSavedAt) {
		writeErr(w, http.StatusConflict, errAnnConcurrent)
		return
	}
	list, err := loadAnnotations(rel)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, errAnnUnreadable+err.Error())
		return
	}
	idx := -1
	for i := range list {
		if list[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		writeErr(w, http.StatusNotFound, "annotation not found")
		return
	}
	out := append(list[:idx], list[idx+1:]...)
	if err := saveAnnotations(rel, out); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"removed": 1,
		"count":   len(out),
		"savedAt": annotationSavedAt(rel),
	})
}

// GET /api/export/json?path=  一键导出标注为 JSON（只允许 GET；path 守卫与 export/md 同结论）
func handleExportJSON(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "GET only")
		return
	}
	rel, _, ok := annotationPathGuard(w, r)
	if !ok {
		return
	}
	list, err := loadAnnotations(rel)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, errAnnUnreadable+err.Error())
		return
	}
	name := strings.TrimSuffix(filepath.Base(rel), filepath.Ext(rel))
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Disposition", contentDisposition(name+".annotations.json"))
	_ = json.NewEncoder(w).Encode(annotationsFile{File: rel, Annotations: list})
}

// GET /api/export/md?path=  一键导出标注为 Markdown
// 「全修」批次 3 收掉批次 1 故意留的口子：读标注失败不再降级成「没有标注」的 200，
// 而是与其它标注接口同口径 —— 500 "annotations file unreadable: <err>"，
// 并且此时**一个字节的导出内容都不写**（先确认读得动，再设下载头、再流式输出）。
// 方法守卫与 export/json 对齐：只允许 GET，其它 → 405 "GET only"。
func handleExportMD(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "GET only")
		return
	}
	rel := r.URL.Query().Get("path")
	mdAbs, err := resolve(rel)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	src, err := os.ReadFile(mdAbs)
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	// 读标注必须在写任何导出内容之前：读不动就 500，响应体就是那个 JSON 错误。
	list, err := loadAnnotations(rel)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, errAnnUnreadable+err.Error())
		return
	}

	name := strings.TrimSuffix(filepath.Base(rel), filepath.Ext(rel))
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.Header().Set("Content-Disposition", contentDisposition(name+".reviewed.md"))

	body := string(src)
	fmt.Fprintf(w, "<!-- just-edit export | file: %s | time: %s -->\n\n", rel, now().Format(time.RFC3339))
	fmt.Fprint(w, body)

	fmt.Fprintf(w, "\n\n---\n\n## Review Annotations (%d)\n\n", len(list))
	for i, a := range list {
		status := "open"
		if a.Status == "resolved" {
			status = "resolved"
		}
		fmt.Fprintf(w, "### [%d] %s - %s (%s)\n\n", i+1, annTypeLabel(a.Type), a.Author, status)
		if a.Range.Text != "" {
			fmt.Fprintf(w, "> quoted: %s\n\n", strings.ReplaceAll(a.Range.Text, "\n", " "))
		}
		if a.Note != "" {
			fmt.Fprintf(w, "note: %s\n\n", a.Note)
		}
	}
}

func annTypeLabel(t string) string {
	switch t {
	case "highlight":
		return "highlight"
	case "insert":
		return "insert-suggest"
	case "delete":
		return "delete-mark"
	case "replace":
		return "replace"
	case "comment":
		return "comment"
	}
	return t
}
