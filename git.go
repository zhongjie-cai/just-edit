// Git：内存态凭据 + 本程序自充的一次性 credential helper + 状态 / 分支 / 提交 / 远端接口。
//
// 「全修」批次 3 定下的对外契约（语义以本注释为准）：
//   - 守卫顺序一律「方法 → 是否 Git 仓库 → 参数校验」：误用方法永远 405，
//     不再因为目录是不是仓库而漂到 400；文案统一英文 "GET only" / "POST only"。
//   - 凭据三接口（cred / cred-status / cred-clear）只反映本进程内存态，与「是不是仓库」无关，
//     所以都不带 isGitRepo 守卫（非仓库也能设 / 看 / 清）。
//   - git 命令失败不再一律 500：按 gitFailure 的固定分类表映射状态码，响应体在原有字段上
//     **只增不减**（错误响应 = {error, category}，成功响应 = {ok, output}）。
//   - 顺序硬要求：git 的原始输出先经 capGitOut（redactCred 脱敏 + 截断）才能参与分类、
//     才能写进响应，杜绝「把 stderr 里的口令 / 令牌外泄」的回归。

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ---------------- Git（在稿件根目录内调用系统 git） ----------------

// gitCred 是一份 HTTPS 凭据（用户名 + 密码 / Personal Access Token）。
// 只保存在服务进程内存里：不写任何文件、不写 .git/config，进程重启即失效。
type gitCred struct {
	Username string
	Password string
	Host     string // 可空：留空表示对所有 host 生效
	SetAt    time.Time
	FromEnv  bool // 由环境变量 JUST_EDIT_GIT_USER / JUST_EDIT_GIT_PASS 预置
}

var (
	credMu       sync.Mutex
	gitCredStore *gitCred
)

// helperEnvUser / helperEnvPass / helperEnvHost 是本程序与它自身（作为 git
// credential helper 被再次拉起）之间传递凭据的通道：环境变量只存在于子进程环境块里，
// 不出现在命令行参数、也不落盘。
const (
	helperEnvUser = "JUST_EDIT_GIT_USER"
	helperEnvPass = "JUST_EDIT_GIT_PASS"
	helperEnvHost = "JUST_EDIT_GIT_HOST"
)

// envGitCloneTimeout 限制一次克隆的总时长（见 cloneTimeout）：远端不可达或大仓库时，
// 界面要拿到一个结论，而不是永远转圈。
const envGitCloneTimeout = "JUST_EDIT_GIT_CLONE_TIMEOUT"

// envGitName / envGitEmail 预置**提交身份**（git commit 用的 user.name / user.email）。
// 容器里几乎必须：镜像里没有 ~/.gitconfig，卷里的仓库也没有 local 配置，
// git 会直接 `Author identity unknown … unable to auto-detect email address`。
//
// 其中 **email 是关键**：它决定这行改动归谁，写错了只能改写历史修，所以绝不凭空造
// （不拿账户名拼 @users.noreply.github.com 之类：host 不一定是 GitHub，而且登录账户常常是机器账号）。
// **name 可以省**：它只是提交里的显示名，留空时按「登录账户名 → email 的 @ 前缀」补，
// 这样常见的个人部署只需要给一个变量。
const (
	envGitName  = "JUST_EDIT_GIT_NAME"
	envGitEmail = "JUST_EDIT_GIT_EMAIL"
)

// gitIdentity 是一次提交身份的内存态（同样不落盘、不写 .git/config）。
// Name 允许为空：真正用的时候由 effectiveIdentityLocked 按上面的顺序补。
type gitIdentity struct {
	Name    string
	Email   string
	FromEnv bool
	SetAt   time.Time
}

// nameSource 说明「这次用的 name 是哪来的」，随 cred-status 回给界面，避免用户猜。
const (
	nameSourceExplicit = "explicit"     // 使用者填的
	nameSourceAccount  = "account"      // 补的：登录账户名（JUST_EDIT_GIT_USER / 网页里填的用户名）
	nameSourceEmail    = "email-prefix" // 补的：email 的 @ 前面那一段
)

var (
	identMu       sync.Mutex
	gitIdentStore *gitIdentity
)

// safeIdentName 校验 user.name：长度、控制字符、git 用来分隔 name/email 的尖括号与引号都不许有。
// 值是经 argv（-c user.name=…）交给 git 的，不经 shell，但坏字符仍会让 git 的 config 解析出怪相。
func safeIdentName(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	return !strings.ContainsAny(s, "\r\n\t\"'<>\\")
}

// safeIdentEmail 校验 user.email：一个 @、不含空白与控制字符。（不做 RFC 级校验：
// 企业内部 git 常用 @git.local 这种形状，卡太严只会挡住真人。）
func safeIdentEmail(s string) bool {
	if s == "" || len(s) > 254 || strings.ContainsAny(s, "\r\n\t\"'<>\\ ") {
		return false
	}
	return strings.Count(s, "@") == 1
}

// setGitIdentity 设置（或清除，两者皆空时）内存里的提交身份。
// email 空而 name 非空是没意义的（归因靠 email），调用方自己挡在前面。
func setGitIdentity(name, email string, fromEnv bool) {
	identMu.Lock()
	defer identMu.Unlock()
	if name == "" && email == "" {
		gitIdentStore = nil
		return
	}
	gitIdentStore = &gitIdentity{Name: name, Email: email, FromEnv: fromEnv, SetAt: now()}
}

// loadGitIdentityFromEnv 在启动时读一次环境变量预置。
// 只给 email 就够（name 用的时候补）；只给 name 则警告并忽略 —— 那没法构成身份。
func loadGitIdentityFromEnv() {
	name := strings.TrimSpace(os.Getenv(envGitName))
	email := strings.TrimSpace(os.Getenv(envGitEmail))
	if name == "" && email == "" {
		return
	}
	if email == "" {
		logInfof("警告：只提供了 %s 没有 %s —— 提交归谁是由 email 决定的，name 可以留空（会自动用登录账户名或 email 前缀），email 不能省；本次未启用提交身份", envGitName, envGitEmail)
		return
	}
	if (name != "" && !safeIdentName(name)) || !safeIdentEmail(email) {
		logInfof("警告：提交身份含非法字符（%s / %s），未启用", envGitName, envGitEmail)
		return
	}
	setGitIdentity(name, email, true)
	who := name
	if who == "" {
		who = "（留空：用时自动补，优先登录账户名、其次 email 前缀）"
	}
	logInfof("git commit identity loaded in memory (name=%s email=%s)", who, email)
}

// effectiveIdentityLocked 算出真正要交给 git 的身份；**调用方必须已持有 credMu 与 identMu**
// （统一按 credMu → identMu 的顺序，见 identityArgs 与 credPublic）。
// email 为空（没设身份）时返回三个空串。
func effectiveIdentityLocked() (name, email, source string) {
	if gitIdentStore == nil || gitIdentStore.Email == "" {
		return "", "", ""
	}
	email = gitIdentStore.Email
	if n := gitIdentStore.Name; n != "" {
		return n, email, nameSourceExplicit
	}
	if gitCredStore != nil && gitCredStore.Username != "" {
		return gitCredStore.Username, email, nameSourceAccount
	}
	if i := strings.Index(email, "@"); i > 0 {
		return email[:i], email, nameSourceEmail
	}
	return "", "", "" // 理论上到不了：email 过校验就必然有非空前缀
}

// identityArgs 给需要作者身份的 git 命令前置 `-c user.name=… -c user.email=…`；没设就返回空。
// 刻意用 -c（只作用于这一条命令）而不是 `git config --global`：
// 前者不留痕迹，后者会把身份写进容器里的全局配置，换镜像就没了、还影响同一容器里的其它仓库。
// 顺带说明为什么不靠 git 自带的 GIT_AUTHOR_*：那样要四个变量（实测只给 GIT_AUTHOR_NAME/EMAIL
// 会改报 "Committer identity unknown"），而 -c user.* 一次把作者与提交者都定下来。
func identityArgs() []string {
	credMu.Lock()
	defer credMu.Unlock()
	identMu.Lock()
	defer identMu.Unlock()
	name, email, _ := effectiveIdentityLocked()
	if email == "" {
		return nil
	}
	return []string{"-c", "user.name=" + name, "-c", "user.email=" + email}
}

// POST /api/git/ident  {name,email}  设置内存里的提交身份；两个都留空 = 清除
// （清除后 git 会回到「仓库 local / 全局配置」那套，也就是原生行为）。
// email 必须有（它决定归因），name 可以省 —— 用的时候按「登录账户名 → email 前缀」补。
func handleGitIdent(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	var req struct {
		Name  string `json:"name"`
		Email string `json:"email"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	name := strings.TrimSpace(req.Name)
	email := strings.TrimSpace(req.Email)
	if email == "" && name != "" {
		writeErr(w, http.StatusBadRequest, "只有 name 不够：提交归谁是由 email 决定的。name 可以留空（会自动用登录账户名，没有账户时用 email 的 @ 前缀）；两个都留空 = 清除")
		return
	}
	if name != "" && !safeIdentName(name) {
		writeErr(w, http.StatusBadRequest, "name 不合法（不能含换行、引号、尖括号或反斜杠，最长 128 字节）")
		return
	}
	if email != "" && !safeIdentEmail(email) {
		writeErr(w, http.StatusBadRequest, "email 不合法（需要恰好一个 @，不含空白与尖括号引号）")
		return
	}
	setGitIdentity(name, email, false)
	if email == "" {
		logInfof("git commit identity cleared from memory")
	} else {
		logInfof("git commit identity loaded in memory (name=%s email=%s)", name, email)
	}
	writeJSON(w, http.StatusOK, credPublic())
}

var (
	helperOnce sync.Once
	helperPath string
	helperErr  error
)

// isCredentialHelperCall 判断本次启动是不是被 git 当作凭据助手拉起：
// git 调用助手时固定传 get / store / erase，正好与普通启动参数（以 - 开头）不冲突。
func isCredentialHelperCall(argv []string) bool {
	if len(argv) < 2 {
		return false
	}
	switch argv[1] {
	case "get", "store", "erase":
		return true
	}
	return false
}

// runCredentialHelper 让本程序充当一次性 git credential helper。
// git 通过 stdin 送 protocol / host / path 等键值；我们只在 get 时把内存里的凭据交回 git，
// store / erase 一律静默忽略，所以凭据永远不会被持久化到磁盘。
func runCredentialHelper(argv []string) int {
	mode := "get"
	if len(argv) >= 2 {
		mode = argv[1]
	}
	fields := map[string]string{}
	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok {
			fields[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	// Scan 退出可能是因为出错，而不是正常读到结尾（管道提前关闭、行超过 64 KiB 等）。
	// 必须查这一次 sc.Err()：读坏了就意味着 fields 可能不完整（比如 host 没读全），
	// 这时凭据照发出去有外泄风险，所以宁可不作答、非零退出，让 git 报错，
	// 错误会经 runGitAuth 的 stderr 回传到前端弹窗。
	if err := sc.Err(); err != nil {
		fmt.Fprintf(os.Stderr, "just-edit credential helper: 读取 git 输入失败: %v\n", err)
		return 1
	}
	if mode != "get" {
		return 0 // 不持久化、不擦除：内存态凭据由本服务自己管理
	}
	user, pass := os.Getenv(helperEnvUser), os.Getenv(helperEnvPass)
	if user == "" || pass == "" {
		return 0 // 没有可用凭据，交给 git 自行处理（GIT_TERMINAL_PROMPT=0 会使其直接失败）
	}
	if want := os.Getenv(helperEnvHost); want != "" {
		if got := fields["host"]; got != "" && !strings.EqualFold(got, want) {
			return 0 // 限定了 host，避免把令牌发去别的站点
		}
	}
	fmt.Printf("username=%s\npassword=%s\n", user, pass)
	return 0
}

// selfHelperPath 返回本可执行文件路径，供 git -c credential.helper==<path> 使用。
func selfHelperPath() (string, error) {
	helperOnce.Do(func() {
		exe, err := os.Executable()
		if err != nil {
			helperErr = err
			return
		}
		if exe == "" {
			helperErr = fmt.Errorf("cannot locate own executable")
			return
		}
		helperPath = filepath.ToSlash(exe)
	})
	return helperPath, helperErr
}

// credPublic 只暴露可公开的信息，绝不回传密码 / 令牌。
// 顺带带上**提交身份**（name / email / identitySet）：它不是秘密，而且与「有没有配凭据」是两回事
// —— 公开仓库不需要凭据，但 commit 一样需要身份。锁顺序固定为 credMu → identMu（别处不反向套）。
func credPublic() map[string]any {
	credMu.Lock()
	defer credMu.Unlock()
	identMu.Lock()
	defer identMu.Unlock()
	out := map[string]any{"configured": gitCredStore != nil, "isRepo": isGitRepo}
	if gitCredStore != nil {
		src := "memory"
		if gitCredStore.FromEnv {
			src = "env"
		}
		out["source"] = src
		out["username"] = gitCredStore.Username
		out["host"] = gitCredStore.Host
		out["set_at"] = gitCredStore.SetAt.Format(time.RFC3339)
	}
	// 提交身份回给界面的是**真正会用的那一份**：name 留空时这里已经是补好的值，
	// nameSource 说明它是填的还是补的（account = 登录账户名，email-prefix = email 的 @ 前缀）。
	name, email, source := effectiveIdentityLocked()
	out["identitySet"] = email != ""
	out["name"] = name
	out["email"] = email
	out["nameSource"] = source
	return out
}

var credURLRe = regexp.MustCompile(`(?i)://[^/@\s]+@`)

// redactCred 抹掉 git 输出里可能出现的 https://user:token@host 形式，避免令牌流到前端或日志。
func redactCred(s string) string {
	return credURLRe.ReplaceAllString(s, "://***@")
}

// capGitOut 截断过长的 git 输出，保留尾部（结论与报错通常在最后）。
func capGitOut(s string) string {
	s = strings.TrimSpace(redactCred(s))
	const max = 6000
	if len(s) <= max {
		return s
	}
	return "…(前段输出已截断)…\n" + s[len(s)-max:]
}

// gitFailureSpecs 是「git 失败文案 → (状态码, 类别)」的固定分类表，声明顺序就是优先级。
// patterns 一律写成小写：gitFailure 把待匹配文本 ToLower 之后再比，所以匹配大小写不敏感。
// 这张表就是对外契约的一部分：改它等于改状态码，必须同步 api_test.go 里的契约用例与 README 的表。
// 认不出的输出一律落到最后的 500 / unknown。
var gitFailureSpecs = []struct {
	status   int
	category string
	patterns []string
}{
	{http.StatusUnauthorized, "auth", []string{
		"authentication failed",
		"invalid credentials",
		"could not read username",
		"permission denied (publickey)",
		"terminal prompts disabled",
		"authentication required",
	}},
	{http.StatusBadGateway, "network", []string{
		"could not resolve host",
		"failed to connect",
		"connection refused",
		"timed out",
		"unable to access",
		"the remote end hung up unexpectedly",
		"rpc failed",
	}},
	{http.StatusNotFound, "ref-missing", []string{
		"does not exist",
		"not a valid object name",
		"unknown revision",
		"did not match any file(s) known to git",
		"did not match any files", // git add <不存在的文件> 的实际文案，不带 "known to git"
	}},
	{http.StatusConflict, "conflict", []string{
		"already exists",
		"non-fast-forward",
		"rejected", // 覆盖 push 的 "was rejected" 与 "were rejected"
		"cannot lock ref",
		"would be overwritten",
		"conflict (content)", // pull / merge 撞车
		"automatic merge failed",
		"merge conflict",
	}},
	{http.StatusBadRequest, "identity", []string{
		// git 没有作者身份时（容器里最典型：没有 ~/.gitconfig，卷里的仓库也没 local 配置）：
		//   fatal: Author identity unknown … Please tell me who you are …
		//   fatal: unable to auto-detect email address (got 'root@079ffc90967f.(none)')
		// 这不是「用错了参数」，是缺一份身份，得给能照着做的中文指引（见 handleGitCommit）。
		"author identity unknown",
		"please tell me who you are",
		"unable to auto-detect email address",
	}},
	{http.StatusBadRequest, "usage", []string{
		"nothing to commit",
		"nothing added to commit",
		"usage:",
		"not a git repository",
		"does not appear to be a git repository",
		"no such remote",
		"unknown command",
	}},
}

// gitFailure 把一次 git 命令失败归类成 (状态码, 类别)，认不出就是 500 / "unknown"。
// 匹配优先级：stderr 优先，其次 stdout；同一份文本内按 gitFailureSpecs 的声明顺序。
//
// 传进来的必须是**已经脱敏**的文本（调用方一律先过 capGitOut）：
// 一是绝不让藏在 URL 里的口令参与判定（否则会按凭据片段误分类），
// 二是保证「写进响应的」与「用来分类的」是同一份已脱敏文本。
func gitFailure(stderr, stdout string) (int, string) {
	for _, text := range []string{strings.ToLower(stderr), strings.ToLower(stdout)} {
		for _, spec := range gitFailureSpecs {
			for _, p := range spec.patterns {
				if strings.Contains(text, p) {
					return spec.status, spec.category
				}
			}
		}
	}
	return http.StatusInternalServerError, "unknown"
}

// respondGitFailure 写 git 命令失败的响应：先 capGitOut（脱敏 + 截断），据此分类，
// 再把状态码、category 与已脱敏的正文一起写出。prefix 是 handler 自己补的中文说明（可为空）。
// 正文优先取 stderr；stderr 空得没法给用户看时退回 stdout —— git 有几条结论是写到 stdout 的
// （最典型的就是 git commit 在干净工作区上的 "nothing to commit, working tree clean"），
// 旧实现同样不给正文，这里只是把空文案补上，不减少任何字段。
func respondGitFailure(w http.ResponseWriter, stderr, stdout, prefix string) {
	status, category, safeErr, safeOut := classifyGit(stderr, stdout)
	msg := safeErr
	if msg == "" {
		msg = safeOut
	}
	if msg == "" {
		// git 一个字都没说（被信号杀掉、或结论只在 stdout 且为空）。空正文等于没线索，一定要补一句。
		msg = "[git 没有输出任何信息] 退出细节见服务器日志里同一时刻的 [git] 行（Git 菜单 →「服务器日志 / 诊断…」）"
	}
	writeJSON(w, status, map[string]any{"error": prefix + msg, "category": category})
}

func runGit(args ...string) (string, string, error) {
	return runGitAuth(false, args...)
}

// safeDirArgs 给每条 git 命令都前置 `-c safe.directory=<目录>`。
//
// git 2.35.2 起有「可疑所有权」保护：仓库属主的 uid 与当前进程不一致就直接拒绝干活 ——
// `fatal: detected dubious ownership in repository at '/opt/data'`。
// 容器里这几乎是必然：镜像里的运行用户与 NAS 卷里那个目录的属主往往不是同一个 uid，
// 哪怕目录本身读写权限完全开放也一样（这条看的不是权限，是属主）。
// 这里只把「自己配置的那个稿件根目录」写进白名单，**不用 safe.directory=\***，
// 那等于把这条保护整个关掉。
func safeDirArgs(extra string) []string {
	args := []string{"-c", "safe.directory=" + rootDir}
	if extra != "" && extra != rootDir {
		args = append(args, "-c", "safe.directory="+extra)
	}
	return args
}

// dubiousOwnershipPath 从 git 的报错里取出它说的那个工作树路径，取不到返回空串。
// -root 位于某个仓库的子目录时，git 报的是**上层**那个仓库根（不是 rootDir），
// 白名单只加 rootDir 就不够，得按它给的路径补一条再试一次。
//
//	fatal: detected dubious ownership in repository at '/opt/data/books'
func dubiousOwnershipPath(text string) string {
	const marker = "detected dubious ownership in repository at '"
	i := strings.Index(strings.ToLower(text), strings.ToLower(marker))
	if i < 0 {
		return ""
	}
	rest := text[i+len(marker):]
	end := strings.Index(rest, "'")
	if end <= 0 {
		return ""
	}
	return rest[:end]
}

func runGitAuth(useAuth bool, args ...string) (string, string, error) {
	out, eerr, err := runGitCmd(useAuth, "", args...)
	if err == nil {
		return out, eerr, err
	}
	// 只在「可疑所有权」这一类上补救：按 git 自己给出的路径补一条白名单，重试一次。
	if extra := dubiousOwnershipPath(eerr); extra != "" && extra != rootDir {
		logWarnf("[git] 报「可疑所有权」（%s）：补一条 safe.directory 后重试一次；"+
			"这是容器里卷属主 uid 与镜像运行用户不一致的典型现象", extra)
		return runGitCmd(useAuth, extra, args...)
	}
	return out, eerr, err
}

// runGitCmd 执行一条普通 git 命令（无超时、不报进度）。真正的实现在 gitExec。
func runGitCmd(useAuth bool, extraSafeDir string, args ...string) (string, string, error) {
	return gitExec(context.Background(), useAuth, extraSafeDir, nil, "", args...)
}

// stepSink 是「这一步 git 的现场」的接收端：克隆用 cloneProgress，远端操作用 gitOp。
// 只有一个方法，两边都能接，gitExec 不必知道是谁在听。
type stepSink interface {
	step(phase, line string)
}

// isNetworkGitCommand 判断这条 git 命令会不会走网络。
// 看的是**第一个真子命令**（跳过 `-c <值>` 与别的选项），所以
// `git push`、`git -c credential.helper=… fetch origin` 会被认出来，
// `git -c user.name=… commit -m …`、`git status` 不会 —— 网络看门狗只加在真需要它的命令上。
func isNetworkGitCommand(args []string) bool {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "-c" {
			i++ // 它的值
			continue
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		switch a {
		case "fetch", "pull", "push", "clone", "ls-remote", "fetch-pack", "send-pack", "upload-pack", "http-fetch", "http-push":
			return true
		}
		return false
	}
	return false
}

// lowSpeedSecs / netSpeedArgs：「TCP 连上了但对端永远不说话」的看门狗。
//
// 这是 NAS 上「push 完全没响应」最典型的形态：到 GitHub 的连接建得起来，后续却不来字节，
// 而 git/curl 默认**不设**低速限制，于是能一直等下去（实测：同一个不说话的对端，
// 不加限制 60 秒还在等；加 `-c http.lowSpeedLimit=1024 -c http.lowSpeedTime=5` 就 5 秒回
// `fatal: unable to access …: Operation too slow. Less than 1024 bytes/sec transferred the last 5 seconds`）。
// JUST_EDIT_GIT_LOW_SPEED = 秒数（默认 30；0 = 关掉，只靠 JUST_EDIT_GIT_REMOTE_TIMEOUT 兜底）。
func lowSpeedSecs() int {
	const dflt = 30
	raw := strings.TrimSpace(os.Getenv(envGitLowSpeed))
	if raw == "" {
		return dflt
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		logWarnf("[git] 警告：%s=%q 不是非负秒数，按默认 %d 秒处理", envGitLowSpeed, raw, dflt)
		return dflt
	}
	return n
}

func netSpeedArgs() []string {
	s := lowSpeedSecs()
	if s <= 0 {
		return nil
	}
	return []string{"-c", "http.lowSpeedLimit=1024", "-c", "http.lowSpeedTime=" + strconv.Itoa(s)}
}

// gitArgsForLog 把一条 git 命令折成日志里的一行：脱敏（URL 里的 user:token）、压掉换行、限长。
// 提交信息也会出现在参数里 —— 这是故意的（「那次到底提交了什么」值得留下一行），
// 但长度必须压住，不然一行日志能把环形缓冲挤没。
func gitArgsForLog(full []string) string {
	s := redactCred("git " + strings.Join(full, " "))
	s = strings.NewReplacer("\r", " ", "\n", " ⏎ ", "\t", " ").Replace(s)
	if len(s) > 300 {
		s = s[:300] + "…（参数已截断）"
	}
	return s
}

// tailOneLine 取输出的尾部若干字节并压成一行，给日志用（响应里的正文另走 capGitOut，不经过这里）。
func tailOneLine(s string, n int) string {
	s = redactCred(strings.TrimSpace(s))
	if s == "" {
		return "（无输出）"
	}
	if len(s) > n {
		s = "…" + s[len(s)-n:]
	}
	return strings.NewReplacer("\r", " ", "\n", " ⏎ ", "\t", " ").Replace(s)
}

// activeGitCmds 数着「现在有几条 git 命令在飞」。收尸（reapAdoptedZombies）只在它为 0 时做：
// 否则可能抢走 exec 正在等的退出状态，把无关的那次命令变成一句假错误。
var activeGitCmds atomic.Int32

// gitExec 是所有 git 调用的落点：拼参数、设工作目录与环境、执行、返回 stdout / stderr / 错误。
// safe.directory 白名单在最前，useAuth=true 时再插一次性凭据助手，把内存里的登录信息喂给 git，
// 会走网络的命令最后再带上低速看门狗（netSpeedArgs）。
// 所有 git 调用都设 GIT_TERMINAL_PROMPT=0，避免 git 卡在服务器终端的账号/密码提示上。
//
// prog != nil 时 stderr（以及 stdout）一边累积一边送进现场状态，phase 用来标「现在在第几步」；
// ctx 带截止时间时，**整组进程**会被杀掉（git 还会另起 git-remote-http / git-lfs），
// 返回的 err 里带 context.DeadlineExceeded。
func gitExec(ctx context.Context, useAuth bool, extraSafeDir string, prog stepSink, phase string, args ...string) (string, string, error) {
	cfg := safeDirArgs(extraSafeDir)
	env := append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	if useAuth {
		credMu.Lock()
		c := gitCredStore
		credMu.Unlock()
		if c != nil {
			if helper, err := selfHelperPath(); err == nil {
				// 两条 -c：先用空值 credential.helper= 清空机器上已配好的助手（如 Git Credential
				// Manager），否则它会抢先应答，用户在网页里填的凭据就被绕过；再把助手设成本
				// 可执行文件的路径（正斜杠形式：含 / 的值 git 直接当路径执行，不查 git-credential-*）。
				cfg = append(cfg, "-c", "credential.helper=", "-c", "credential.helper="+helper)
				env = append(env,
					helperEnvUser+"="+c.Username,
					helperEnvPass+"="+c.Password,
					helperEnvHost+"="+c.Host,
				)
				// 凭据挂在这条 git 的**整个进程环境**里，git 自己起的子进程都会继承 —— 包括仓库里的
				// hook（pre-push、post-checkout…）。要触发它得先能往这个仓库的 .git/hooks 里写东西，
				// 那种人已能读进程内存，所以默认不改变行为（禁用 hook 会连带废掉 git-lfs 的 pre-push）。
				// 想在部署侧彻底断掉这条路就开 JUST_EDIT_GIT_DISABLE_HOOKS：带凭据的命令一律加
				// `-c core.hooksPath=<一个不存在的目录>`。实测（alpine 镜像里 git 2.56）：正常情况
				// pre-push/pre-commit 会跑；加上这条后 hook 不跑、命令本身照常成功（rc=0，不报错）。
				if gitHooksDisabled() {
					cfg = append(cfg, "-c", "core.hooksPath="+disabledHooksPath())
				}
			}
		}
	}
	net := isNetworkGitCommand(args)
	if net {
		cfg = append(cfg, netSpeedArgs()...)
	}
	// 远端操作的护栏挂在「命令」这一层：调用方（以及现有测试的打桩点）仍旧只是 runGitAuth，
	// 但只要有一次进行中的远端操作，网络命令就自动享有它的截止时间与现场状态。
	if prog == nil && net {
		if op := remoteOps.peekActive(); op != nil {
			prog = op
			if d, ok := op.guardDeadline(); ok {
				var cancel context.CancelFunc
				ctx, cancel = context.WithDeadline(ctx, d)
				defer cancel()
			}
		}
	}
	full := append(cfg, args...)

	cmd := exec.CommandContext(ctx, "git", full...)
	cmd.Dir = rootDir
	cmd.Env = env
	if attr := childSysAttr(); attr != nil {
		cmd.SysProcAttr = attr
	}
	// 到点杀**整组**：只杀 git 本身会在容器里留下永远不退出、还在占着连接的 git-remote-http。
	// 杀之前先记下孙进程（childPIDs）：git 一死它们就被过继给本进程（PID 1），
	// 没人 wait 就会以 Z 状态僵尸在 ps 里 —— 实测就是 [git] 与 [git-remote-http] 两行。
	// 用带缓冲的通道把名单交给主 goroutine（Cancel 跑在另一个 goroutine 里，直接共享变量会被 race 检测器盯上）。
	orphanCh := make(chan []int, 1)
	cmd.Cancel = func() error {
		// Process 可能还是 nil（打桩 Run 的用例里根本没 Start）：不设防就会 panic。
		if p := cmd.Process; p != nil {
			select {
			case orphanCh <- descendantPIDs(p.Pid):
			default:
			}
		}
		logWarnf("[git] 到达时限，终止进程：%s", killChildTree(cmd.Process))
		return nil
	}
	cmd.WaitDelay = 3 * time.Second

	var stdout bytes.Buffer
	sw := &progressWriter{prog: prog, phase: phase}
	cmd.Stderr = sw
	// 克隆流程里 stdout 也喂给现场状态（只转进度、不进 stderr 那份文本）：
	// 「Initialized empty Git repository…」「Switched to a new branch…」这类每一步的说明
	// 在不同 git 版本 / 平台上会走 stdout 或 stderr，两路都收，界面才不管什么平台都能看到叙事。
	if prog != nil {
		cmd.Stdout = io.MultiWriter(&stdout, &progressWriter{prog: prog, phase: phase, quiet: true})
	} else {
		cmd.Stdout = &stdout
	}

	what := gitArgsForLog(full)
	started := now()
	logDebugf("[git] 开始：%s（目录 %s，凭据 %v，低速看门狗 %s）",
		what, rootDir, useAuth, lowSpeedNote())
	activeGitCmds.Add(1)
	err := cmd.Run()
	activeGitCmds.Add(-1)
	reapTick()
	// 孙进程常常比 git 晚一点点才死（curl 断开 → helper 才退），当场扫一次会漏。
	time.AfterFunc(400*time.Millisecond, reapTick)
	time.AfterFunc(2*time.Second, reapTick)
	if n := reapPIDs(collectOrphans(orphanCh)); n > 0 {
		logInfof("[git] 顺带收掉了 %d 个被过继给本进程的 git 孙进程（不然它们会僵尸在 ps 里）", n)
	}
	if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		// 把「是我们到点杀的」明确出来：exec 只回一句 `signal: killed''，
		// 上层没法区分我们自己杀的与被 OOM / 外部杀掉的情况。
		err = fmt.Errorf("到达时限被中止（%v）: %w", err, context.DeadlineExceeded)
	}
	d := now().Sub(started)
	switch {
	case err != nil:
		logWarnf("[git] 失败：%s 用时 %s：%v；git 输出尾部：%s",
			what, fmtDurGo(d), err, tailOneLine(sw.buf.String(), 400))
	case net:
		// 远端操作的成败一定留痕（info）：这是「那次 push 到底成没成」最硬的一条证据。
		logInfof("[git] 完成：%s 用时 %s（stdout %d B，stderr %d B）", what, fmtDurGo(d), stdout.Len(), sw.buf.Len())
	default:
		logDebugf("[git] 完成：%s 用时 %s（stdout %d B，stderr %d B）", what, fmtDurGo(d), stdout.Len(), sw.buf.Len())
	}
	return stdout.String(), sw.buf.String(), err
}

// reapTick 在一条 git 结束后顺手收掉挂在我们名下的僵尸进程（容器里本进程就是 PID 1，
// git 的孙进程会被过继过来，没人 wait 就永远留在 ps 里 —— 实测一次普通 push 会留一个 [git]）。
func reapTick() {
	if n := reapAdoptedZombies(frpcPID()); n > 0 {
		logInfof("[git] 收掉了 %d 个挂在本进程名下的僵尸进程", n)
	}
}

// collectOrphans 取 Cancel 交出来的孙进程名单（没有就 nil）。
func collectOrphans(ch chan []int) []int {
	select {
	case pids := <-ch:
		return pids
	default:
		return nil
	}
}

// lowSpeedNote 给日志用的看门狗描述。
func lowSpeedNote() string {
	s := lowSpeedSecs()
	if s <= 0 {
		return "关闭"
	}
	return fmt.Sprintf("低于 1024 B/s 且 %d s 就断", s)
}

// ---------------- 克隆进度：状态存内存，前端轮询 ----------------
//
// 为什么轮询而不是 SSE / WebSocket：这个仓库对外只有「一问一答的 JSON 接口」，
// 加一条流式通道就得处理 flush、断线重连、CORS、登录头怎么带 —— 而克隆进度每秒一变，
// 前端 800ms 问一次就够用，实现面小得多，也不会因为中间隔了一层反代缓冲而看不到进度。

// cloneProgress 是一次克隆的现场（同一进程同时只允许一个克隆，见 handleGitClone 的 409 守卫）。
type cloneProgress struct {
	mu      sync.Mutex
	active  bool
	done    bool
	phase   string   // 准备 / init / 配置远端 / 抓取远端 / 读取分支 / 检出
	line    string   // git 最新那条进度行（已按 \r 折过）
	log     []string // 最近若干条有意义的输出，给界面当尾巴看
	percent int      // -1 = git 没给百分比
	started time.Time
	updated time.Time
	errMsg  string
	timeout int64 // 本次生效的超时（毫秒；0 = 不限）
	// deadline 是**整次克隆**的截止点（零值 = 不限）。预算是整体一份，不是每步各给一份：
	// 「最长跑 10 分钟」得是用户理解的那个意思，而不是最坏 5 × 10 分钟。
	deadline time.Time
	attempt  int // 第几次克隆（每次 begin 递增）：前端用它判断「这份现场是不是我刚发起的那次」
}

// newCloneProgress 给测试与初始化用：零值里 percent 得是 -1，不能假装「0%」。
func newCloneProgress() *cloneProgress {
	return &cloneProgress{percent: -1}
}

var cloneProg = newCloneProgress()

// begin 占位开始一次克隆；已有克隆在跑就返回 false。
func (p *cloneProgress) begin(timeoutMs int64) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.active {
		return false
	}
	now := now()
	p.attempt++
	p.active, p.done = true, false
	p.phase, p.line, p.errMsg = "准备", "", ""
	p.log, p.percent, p.timeout = nil, -1, timeoutMs
	p.started, p.updated = now, now
	p.deadline = time.Time{}
	if timeoutMs > 0 {
		p.deadline = now.Add(time.Duration(timeoutMs) * time.Millisecond)
	}
	return true
}

// budgetLeft 返回「这次克隆还剩多少时间」以及「有没有上限」。各步共用这份预算。
func (p *cloneProgress) budgetLeft() (time.Duration, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.deadline.IsZero() {
		return 0, false
	}
	return p.deadline.Sub(now()), true
}

// step 记录「现在在第几步 / 最新一行进度」。line 为空表示这一步刚开始。
func (p *cloneProgress) step(phase, line string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.active {
		return
	}
	if phase != "" {
		p.phase = phase
	}
	if line != "" {
		p.line = line
		p.log = append(p.log, line)
		if len(p.log) > 12 { // 界面只显示尾巴，留 12 条足够看清是在收对象还是在解析 delta
			p.log = p.log[len(p.log)-12:]
		}
		if pct := progressPercent(line); pct >= 0 {
			p.percent = pct
		}
	}
	p.updated = now()
}

// finish 结束一次克隆；errMsg 非空表示失败（原样带 git 的说明）。
func (p *cloneProgress) finish(errMsg string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.active, p.done, p.errMsg = false, true, errMsg
	p.updated = now()
}

// activeSince 在克隆进行中时返回它的开始时刻（给「已经跑了多久」与单飞守卫用）。
func (p *cloneProgress) activeSince() (time.Time, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.active {
		return time.Time{}, false
	}
	return p.started, true
}

// lastPhase 返回这次克隆最后走到的那一步（克隆结束后也要能回答「它停在哪一步」）。
func (p *cloneProgress) lastPhase() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.phase
}

// snapshot 是给 /api/git/clone-status 的响应：只描述现场，不含地址里的凭据信息。
func (p *cloneProgress) snapshot() map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()
	elapsed := int64(0)
	idle := int64(0)
	if !p.started.IsZero() {
		elapsed = now().Sub(p.started).Milliseconds()
		idle = now().Sub(p.updated).Milliseconds()
	}
	return map[string]any{
		"active":      p.active,
		"done":        p.done,
		"attempt":     p.attempt,
		"phase":       p.phase,
		"line":        p.line,
		"log":         append([]string{}, p.log...),
		"percent":     p.percent,
		"elapsedMs":   elapsed,
		"sinceLineMs": idle,
		"timeoutMs":   p.timeout,
		"error":       p.errMsg,
	}
}

// progressPercent 从 git 的进度行里取百分比（"Receiving objects: 42% (12/30)"），没有就 -1。
func progressPercent(line string) int {
	i := strings.Index(line, "%")
	if i <= 0 {
		return -1
	}
	j := i
	for j > 0 && line[j-1] >= '0' && line[j-1] <= '9' {
		j--
	}
	if j == i {
		return -1
	}
	if j > 0 {
		switch line[j-1] {
		case '-', '+', '.': // "-5%" / "1.5%" 这种不是 git 的整数百分比，别硬画进度条
			return -1
		}
	}
	n, err := strconv.Atoi(line[j:i])
	if err != nil || n < 0 || n > 100 {
		return -1
	}
	return n
}

// progressWriter 把 git 的输出同时喂给「完整文本」（响应与错误分类要用）
// 和「进度状态」（界面要用）。git 的进度行靠 \r 覆写，所以按 \r 与 \n 双分隔切段，
// 只把最后一段当成当前进度，别把整段覆写历史塞进界面。
//
// quiet=true 用于 stdout：只往进度状态里转一行一行，不留完整文本 ——
// 响应里的 stdout / stderr 两份文本必须继续各归各，不然错误分类会看到混在一起的东西。
type progressWriter struct {
	buf   bytes.Buffer
	prog  stepSink
	phase string
	quiet bool
}

func (w *progressWriter) Write(b []byte) (int, error) {
	if !w.quiet {
		w.buf.Write(b)
	}
	if w.prog == nil {
		return len(b), nil
	}
	text := string(b)
	for _, seg := range strings.FieldsFunc(text+"\n", func(r rune) bool { return r == '\r' || r == '\n' }) {
		seg = strings.TrimSpace(seg)
		if seg != "" {
			w.prog.step(w.phase, seg)
		}
	}
	return len(b), nil
}

// cloneTimeout 决定一次克隆最多允许跑多久（网络卡死时至少有个结论，而不是永远吊着）。
// JUST_EDIT_GIT_CLONE_TIMEOUT 支持 "10m" / "90s" / "1h30m" 这类写法，也支持裸秒数 "600"；
// 0 或负数 = 不限制。默认 10 分钟。
func cloneTimeout() time.Duration {
	return durFromEnv(envGitCloneTimeout, 10*time.Minute)
}

// cloneTimeoutError 统一的超时文案：说清「整次克隆」的上限、怎么调，并把
// context.DeadlineExceeded 包进去，让上层用 errors.Is 认得出来。
func cloneTimeoutError(to time.Duration) error {
	return fmt.Errorf("整个克隆超过 %s 仍未结束（可以调大 %s，或改用更小的仓库/分支）：%w",
		to, envGitCloneTimeout, context.DeadlineExceeded)
}

// cloneStepRun 执行克隆流程里的一步 git：带超时、带进度、带「可疑所有权」补一条白名单的重试。
// 单独成函数也便于测试里打桩。超时不是让调用方去猜：把 context.DeadlineExceeded 包进错误，
// 上层用 errors.Is 就能区分「网络卡死到点了」与「git 自己报错」。
func cloneStepRun(phase string, useAuth bool, args ...string) (string, string, error) {
	to := cloneTimeout()
	ctx := context.Background()
	var cancel context.CancelFunc
	left, limited := cloneProg.budgetLeft()
	if limited {
		if left <= 0 {
			// 整份预算已经花完：连进程都不必再起，直接按超时收场。
			cloneProg.step(phase, "")
			return "", "", cloneTimeoutError(to)
		}
		ctx, cancel = context.WithTimeout(ctx, left)
		defer cancel()
	}
	cloneProg.step(phase, "")
	out, eerr, err := gitExec(ctx, useAuth, "", cloneProg, phase, args...)
	if err == nil {
		return out, eerr, err
	}
	if extra := dubiousOwnershipPath(eerr); extra != "" && extra != rootDir {
		cloneProg.step(phase, "补一条 safe.directory（"+extra+"）后重试")
		out, eerr, err = gitExec(ctx, useAuth, extra, cloneProg, phase, args...)
		if err == nil {
			return out, eerr, err
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return out, eerr, cloneTimeoutError(to)
	}
	return out, eerr, err
}

// safeRemoteName 校验 git 远端名（origin / upstream 之类），拒绝任何可能被当成参数的路径或选项。
func safeRemoteName(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" || len(s) > 100 {
		return false
	}
	if strings.HasPrefix(s, "-") || strings.Contains(s, "..") {
		return false
	}
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			continue
		}
		switch r {
		case '_', '-', '.':
			continue
		}
		return false
	}
	return true
}

// classifyGit 把一次 git 失败折成 (状态码, category, 已脱敏的 stderr, 已脱敏的 stdout)。
// 脱敏 + 截断一定发生在分类之前（见文件头那条顺序硬要求）。
func classifyGit(stderr, stdout string) (int, string, string, string) {
	safeErr, safeOut := capGitOut(stderr), capGitOut(stdout)
	status, category := gitFailure(safeErr, safeOut)
	// 「not a git repository」这类失败顺手把包级 isGitRepo 置回 false：
	// 外面把 .git 删了 / 换了目录之后，守卫不该一直说「这是仓库」（那会一路报难看的 git 错）。
	markGitRepoStale(safeErr, safeOut)
	return status, category, safeErr, safeOut
}

// respondGitResult 统一返回远端操作（fetch / pull / push）的输出。
// 失败时正文仍是「stderr + 换行 + stdout」那一整段（脱敏 + 截断后），只是状态码按
// gitFailure 分类，并多带一个 category；成功形状 {ok,output} 一字未改。
func respondGitResult(w http.ResponseWriter, out, eerr string, err error) {
	if err != nil {
		status, category, safeErr, safeOut := classifyGit(eerr, out) // 脱敏 + 截断先于分类与写入
		msg := capGitOut(safeErr + "\n" + safeOut)
		if msg == "" {
			// 「错误：（空）」是最没用的错误响应：git 被信号杀掉时就是这样。补一句进程结果。
			msg = "[git 没有输出任何信息] 进程结果：" + capGitOut(err.Error())
		}
		writeJSON(w, status, map[string]any{
			"error":    msg,
			"category": category,
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "output": capGitOut(out + "\n" + eerr)})
}

// ---------------- 远端操作（fetch / pull / push / ls-remote）：现场、单飞、硬超时 ----------------
//
// 这一节解决的是「点了推送，页面什么都没发生，服务器日志也什么都没有」。三层护栏：
//   单飞   同一时刻只允许一个 Git 操作（两个 push 真会互相打架，也会把现场数字搅混）；
//   硬超时 JUST_EDIT_GIT_REMOTE_TIMEOUT（默认 5 分钟）到点**杀整组进程**并回 504，
//          说清上限是多少、怎么调 —— 而不是让浏览器一直吊着（容器里还会留下不退的 git-remote-http）；
//   现场   GET /api/git/op-status 给出「哪条命令、哪一步、最后一行输出、多久没新东西、已用/上限」，
//          外加最近 20 次的结果，所以「刚才那次 push 到底成没成」在网页上就能查到。

// envGitRemoteTimeout 限制一次远端操作的总时长。写法与克隆那一份同口径
// （10m / 90s / 1h30m / 裸秒数 600；0 或负数 = 不限制）。默认 5 分钟。
const envGitRemoteTimeout = "JUST_EDIT_GIT_REMOTE_TIMEOUT"

// envGitLowSpeed 是「TCP 连上了但对端不说话」的看门狗秒数（见 netSpeedArgs 的注释）。
// 0 = 关闭（这时只有 JUST_EDIT_GIT_REMOTE_TIMEOUT 兜底）。默认 30 秒。
const envGitLowSpeed = "JUST_EDIT_GIT_LOW_SPEED"

// envGitNoHooks 打开后，带凭据的 git 命令一律禁用仓库 hook（core.hooksPath 指向一个不存在的目录）。
// 动机见 gitExec 里那段注释：凭据在这条 git 的整个进程环境里，git 起的子进程（含 hook）都会继承。
// 默认关 —— 禁用 hook 会连带废掉 git-lfs 的 pre-push，那是真会坏事的。
const envGitNoHooks = "JUST_EDIT_GIT_DISABLE_HOOKS"

// gitHooksDisabled 读上面那个开关：1 / true / yes / on 都算开（大小写无关）。
func gitHooksDisabled() bool {
	switch strings.ToLower(envOr(envGitNoHooks, "")) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

// disabledHooksPath 是一个故意不存在的目录：git 找不到 hook 就当没有 hook
// （实测既不报错也不影响提交），不需要为此在盘上真的建一个空目录。
func disabledHooksPath() string {
	return filepath.Join(os.TempDir(), "just-edit-hooks-disabled")
}

// durFromEnv 解析时长型环境变量：10m / 90s / 1h30m 这类 Go 写法，或裸秒数 600；
// 0 或负数 = 不限制；认不出就按 dflt 并警告一行。
func durFromEnv(key string, dflt time.Duration) time.Duration {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return dflt
	}
	if d, err := time.ParseDuration(raw); err == nil {
		return d
	}
	if secs, err := strconv.Atoi(raw); err == nil {
		return time.Duration(secs) * time.Second
	}
	logWarnf("[git] 警告：%s=%q 认不出是时长（可用 10m / 90s / 600 这样的秒数），按默认 %s 处理", key, raw, dflt)
	return dflt
}

func remoteTimeout() time.Duration { return durFromEnv(envGitRemoteTimeout, 5*time.Minute) }

const remoteHistSize = 20

// gitOp 是一次远端操作的现场。
type gitOp struct {
	seq       int
	kind      string // push / fetch / pull / ls-remote
	remote    string
	branch    string
	phase     string
	line      string
	log       []string
	started   time.Time
	updated   time.Time
	timeoutMs int64
	// deadline 是这次操作的截止点（零值 = 不限）。gitExec 会照它给命令加截止时间，
	// 所以护栏挂在命令层，调用方不必（也不该）自己管 context。
	deadline time.Time
}

// step 让 *gitOp 满足 stepSink：gitExec 把 git 的每一行输出送到这里。
func (o *gitOp) step(phase, line string) { remoteOps.step(o.seq, phase, line) }

// guardDeadline 在跟踪器的锁内给出截止点（操作已经不活跃、或不限时 → ok=false）。
// 不加锁读 deadline 会被 race 检测器盯上：另一头的 progressWriter 在 I/O goroutine 里写现场。
func (o *gitOp) guardDeadline() (time.Time, bool) {
	remoteOps.mu.Lock()
	defer remoteOps.mu.Unlock()
	if remoteOps.active != o || o.deadline.IsZero() {
		return time.Time{}, false
	}
	return o.deadline, true
}

type opTracker struct {
	mu     sync.Mutex
	active *gitOp
	hist   []map[string]any // 最近 remoteHistSize 次的结果（不含凭据、不含地址）
	seq    int
}

var remoteOps = &opTracker{}

// start 占位开始一次远端操作；已经有操作在跑就不启动（返回 false）。
func (t *opTracker) start(kind, remote, branch string, timeout time.Duration) (*gitOp, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.active != nil {
		return nil, false
	}
	// 克隆也算一次 Git 操作：它跟 fetch/pull/push 一起跑会抢 index.lock，也会把界面上的现场数字搅混。
	// 这里先挡住，handler 层的 activeGitWork 负责把「是谁在跑」说清楚。
	if _, cloning := cloneProg.activeSince(); cloning {
		return nil, false
	}
	t.seq++
	op := &gitOp{seq: t.seq, kind: kind, remote: remote, branch: branch, phase: kind, started: now(), updated: now()}
	if timeout > 0 {
		op.timeoutMs = timeout.Milliseconds()
		op.deadline = op.started.Add(timeout)
	}
	t.active = op
	return op, true
}

// peekActive 返回正在进行的那次操作（没有就 nil）。gitExec 用它给网络命令挂上截止时间与现场。
func (t *opTracker) peekActive() *gitOp {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.active
}

// step 更新现场。seq 对不上（这次操作已经收尾）就什么都不做，避免把上一轮的尾巴写进新一轮。
func (t *opTracker) step(seq int, phase, line string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.active == nil || t.active.seq != seq {
		return
	}
	if phase != "" {
		t.active.phase = phase
	}
	if line != "" {
		t.active.line = line
		t.active.log = append(t.active.log, line)
		if len(t.active.log) > 12 {
			t.active.log = t.active.log[len(t.active.log)-12:]
		}
	}
	t.active.updated = now()
}

// finish 收尾一次操作，并把结果记进历史。
func (t *opTracker) finish(seq int, ok bool, status int, category, brief string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.active == nil || t.active.seq != seq {
		return
	}
	op := t.active
	t.active = nil
	t.appendHistLocked(op.kind, op.remote, op.branch, op.started, now().Sub(op.started), op.phase, ok, status, category, brief)
}

// record 给「不走 remoteGitRun」的操作（克隆）也补一条历史。
// phase 由调用方给（克隆那套自己记着最后走到哪一步），界面上要能回答「它停在哪一步」。
func (t *opTracker) record(kind, remote, branch string, started time.Time, phase string, ok bool, status int, category, brief string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.appendHistLocked(kind, remote, branch, started, now().Sub(started), phase, ok, status, category, brief)
}

func (t *opTracker) appendHistLocked(kind, remote, branch string, started time.Time, dur time.Duration, phase string, ok bool, status int, category, brief string) {
	// brief 一定来自已经脱敏的文本（capGitOut / tailOneLine），历史里绝不该出现令牌。
	t.hist = append(t.hist, map[string]any{
		"kind":       kind,
		"remote":     remote,
		"branch":     branch,
		"startedAt":  started.Format(time.RFC3339),
		"durationMs": dur.Milliseconds(),
		"phase":      phase,
		"ok":         ok,
		"status":     status,
		"category":   category,
		"brief":      brief,
	})
	if len(t.hist) > remoteHistSize {
		t.hist = t.hist[len(t.hist)-remoteHistSize:]
	}
}

// activeBrief 返回正在进行的那次操作（种类 + 已用时长）。
func (t *opTracker) activeBrief() (string, time.Duration, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.active == nil {
		return "", 0, false
	}
	return t.active.kind, now().Sub(t.active.started), true
}

// activeGitWork 把「克隆」与「远端操作」两本账合到一处看：同一时刻只允许一个 Git 操作，
// 不然两边的现场数字会互相搅混，git 自己也可能因为 index.lock 打架。
func activeGitWork() (string, time.Duration, bool) {
	if k, d, ok := remoteOps.activeBrief(); ok {
		return k, d, true
	}
	if st, ok := cloneProg.activeSince(); ok {
		return "clone", now().Sub(st), true
	}
	return "", 0, false
}

// snapshot 是给 /api/git/op-status 的响应：只描述现场与最近结果，不含地址与凭据。
func (t *opTracker) snapshot() map[string]any {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := map[string]any{"active": nil, "recent": append([]map[string]any{}, t.hist...)}
	if a := t.active; a != nil {
		out["active"] = map[string]any{
			"kind":        a.kind,
			"remote":      a.remote,
			"branch":      a.branch,
			"phase":       a.phase,
			"line":        a.line,
			"log":         append([]string{}, a.log...),
			"elapsedMs":   now().Sub(a.started).Milliseconds(),
			"sinceLineMs": now().Sub(a.updated).Milliseconds(),
			"timeoutMs":   a.timeoutMs,
			"startedAt":   a.started.Format(time.RFC3339),
		}
	}
	return out
}

var errGitBusy = errors.New("已有一个 Git 操作在跑")

// gitRunResult 是一次远端操作的完整结论。
// status == 0 表示「按 git 输出的分类表办」；非 0 表示这里已经定好了（busy / timeout）。
type gitRunResult struct {
	out      string
	eerr     string
	err      error
	status   int
	msg      string
	category string
	// prefix 是「失败时要先说的那半句」，比如分支已建好但切换失败 —— 让调用方不必各自拼文案。
	prefix string
}

// remoteGitRun 执行一条会走网络的 git 命令，加上单飞、硬超时与现场状态三层护栏。
func remoteGitRun(kind, remote, branch string, args ...string) gitRunResult {
	to := remoteTimeout()
	op, ok := remoteOps.start(kind, remote, branch, to)
	if !ok {
		k, d, _ := activeGitWork()
		logInfof("[git] 拒绝 %s：已有操作在跑（%s，已用 %s）", kind, k, fmtDurGo(d))
		return gitRunResult{
			err:      errGitBusy,
			status:   http.StatusConflict,
			category: "busy",
			msg: fmt.Sprintf("已经有一个%s在跑（已用 %s）。同一时刻只允许一个 —— "+
				"两个远端操作会互相抢 index.lock，也会把进度搅混。等它结束再试，或看 /api/git/op-status 它到哪一步了。",
				opName(k), fmtDurGo(d)),
		}
	}
	// 一开始就把「哪个远端、带没带凭据、上限多久」写下来：卡住的请求在现场上也得有痕迹。
	logInfof("[git] %s 开始：remote=%s 分支=%s 上限=%s 凭据=%s",
		kind, remoteBrief(remote), orDash(branch), timeoutNote(to), credBrief())
	// 执行仍旧走 runGitAuth：截止时间与现场状态由 gitExec 照「当前有没有活动操作」自动挂上，
	// 这一层不必管 context，既有的打桩点也保持原样。
	out, eerr, err := runGitAuth(true, args...)
	if err == nil {
		remoteOps.finish(op.seq, true, http.StatusOK, "", "")
		logInfof("[git] %s 成功：remote=%s 用时 %s", kind, remoteBrief(remote), fmtDurGo(now().Sub(op.started)))
		return gitRunResult{out: out, eerr: eerr}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		msg := fmt.Sprintf("%s 跑满了 %s 上限（%s），已中止。远端可能是到不了，也可能只是慢。",
			kind, fmtDurGo(to), envGitRemoteTimeout)
		if tailTxt := capGitOut(eerr); tailTxt != "" {
			msg += "\n被中止前 git 的最后输出：\n" + tailTxt
		}
		msg += fmt.Sprintf("\n要更久就调上限（%s=30m）；怀疑是容器到不了这个 host，就在 Git 菜单点「服务器日志 / 诊断」，"+
			"看 [git] 那几行里的「remote=」是什么。", envGitRemoteTimeout)
		logWarnf("[git] %s 超时中止：上限 %s，remote=%s", kind, fmtDurGo(to), remote)
		remoteOps.finish(op.seq, false, http.StatusGatewayTimeout, "timeout", tailOneLine(eerr, 300))
		return gitRunResult{out: out, eerr: eerr, err: err, status: http.StatusGatewayTimeout, category: "timeout", msg: msg}
	}
	status, category, _, _ := classifyGit(eerr, out)
	logWarnf("[git] %s 失败（分类 %s / 状态 %d）：remote=%s；git 输出尾部：%s",
		kind, category, status, remoteBrief(remote), tailOneLine(eerr, 300))
	remoteOps.finish(op.seq, false, status, category, tailOneLine(eerr, 300))
	return gitRunResult{out: out, eerr: eerr, err: err}
}

// localGitOp 把「只动本地仓库 / 工作树」的一组 git 命令也纳入同一把单飞锁。
//
// 为什么必要：commit / checkout / branch 不联网，之前没进护栏，于是「点了提交」与
// 「点了推送」可以同时在跑 —— 两条 git 会抢同一个 index.lock（真实表现是提交报
// `Unable to create '.git/index.lock': File exists`，而界面上一句都看不懂），
// checkout 还会在另一个人写稿件的同时换掉工作树。
// 这里不带超时与低速看门狗（不联网），但同样进 op-status 的现场与历史，
// 「点了没反应」这类问题在诊断面板里一样能看到是谁在跑。
// fn 里自己调 runGit；busy 时 fn 根本不会执行。
func localGitOp(kind, branch string, fn func() gitRunResult) gitRunResult {
	op, ok := remoteOps.start(kind, "", branch, 0)
	if !ok {
		k, d, _ := activeGitWork()
		logInfof("[git] 拒绝 %s：已有操作在跑（%s，已用 %s）", kind, k, fmtDurGo(d))
		return gitRunResult{
			err:      errGitBusy,
			status:   http.StatusConflict,
			category: "busy",
			msg: fmt.Sprintf("已经有一个%s在跑（已用 %s）。同一时刻只允许一个 Git 操作 —— "+
				"两条一起动会互相抢 index.lock，也会把界面上的现场数字搅混。等它结束再试，或看 /api/git/op-status 它到哪一步了。",
				opName(k), fmtDurGo(d)),
		}
	}
	res := fn()
	if res.err == nil {
		remoteOps.finish(op.seq, true, http.StatusOK, "", "")
		logInfof("[git] %s 成功：分支=%s 用时 %s", kind, orDash(branch), fmtDurGo(now().Sub(op.started)))
		return res
	}
	status, category, _, _ := classifyGit(res.eerr, res.out)
	logWarnf("[git] %s 失败（分类 %s / 状态 %d）：分支=%s；git 输出尾部：%s",
		kind, category, status, orDash(branch), tailOneLine(res.eerr+res.out, 300))
	remoteOps.finish(op.seq, false, status, category, tailOneLine(res.eerr+res.out, 300))
	return res
}

// respondRemoteResult 出响应：成功形状 {ok,output} 与既有契约一字不差；busy 409 / 超时 504
// 用 remoteGitRun 写好的正文；其余仍走分类表，正文组成也不变。
func respondRemoteResult(w http.ResponseWriter, res gitRunResult) {
	if res.err == nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "output": capGitOut(res.out + "\n" + res.eerr)})
		return
	}
	if res.status != 0 {
		writeJSON(w, res.status, map[string]any{"error": res.msg, "category": res.category})
		return
	}
	respondGitResult(w, res.out, res.eerr, res.err)
}

// remoteBrief 只是把「没填远端名」显示得清楚些（fetch 不带远端名 = 所有远端）。
// 刻意不在每次远端操作前调 `git remote get-url` 去换 host：那要多起一个进程，
// 而远端地址界面本来就查得到（/api/git/remotes），git 失败时也会自己把它打出来。
func remoteBrief(s string) string {
	if s == "" {
		return "(全部远端)"
	}
	return s
}

// hostOfGitURL 从 git 远端 URL 里只取 scheme://host：账号 / 令牌一律不带出来。
func hostOfGitURL(u string) string {
	u = strings.TrimSpace(redactCred(u))
	if u == "" {
		return "（空）"
	}
	scheme, rest, ok := strings.Cut(u, "://")
	if !ok {
		return "非 http(s) 远端"
	}
	if at := strings.LastIndex(rest, "@"); at >= 0 {
		rest = rest[at+1:]
	}
	host, _, _ := strings.Cut(rest, "/")
	if host == "" {
		return "（无 host）"
	}
	return scheme + "://" + host
}

// logGitEnv 在启动时把 Git 侧的现场写清楚：git 版本、运行用户与稿件目录属主、分支与远端 host。
// 「Git 菜单是死的」「push 没响应」这类问题，第一手证据就是这几行 —— 容器部署时人不在终端旁边，
// 不该要求他去 docker exec 里敲 ps。
func logGitEnv() {
	ver, _, _ := runGit("--version")
	ownerDesc, ownerUID, _ := dirOwner(rootDir)
	logInfof("[boot] git：%s；运行用户 uid=%d gid=%d；稿件目录 %s 属主 %s",
		strings.TrimSpace(ver), os.Getuid(), os.Getgid(), rootDir, ownerDesc)
	if ownerUID >= 0 && os.Getuid() >= 0 && ownerUID != os.Getuid() {
		logInfof("[boot] 提示：稿件目录属主 uid=%d 与本进程 uid=%d 不一致 —— 这正是 git 报 "+
			"「detected dubious ownership」的原因。本程序已为每条命令自动加 safe.directory 白名单，不需要手工配置。",
			ownerUID, os.Getuid())
	}
	if !isGitRepo {
		logInfof("[boot] git 现场：%s 不是 Git 仓库（Git 菜单里只有「克隆」与凭据 / 身份可用）", rootDir)
		return
	}
	br, _, _ := runGit("rev-parse", "--abbrev-ref", "HEAD")
	logInfof("[boot] git 现场：分支=%s 远端=[%s]", strings.TrimSpace(br), remoteSummary())
}

// remoteSummary 把远端列成 "origin→https://github.com" 这样的短串（只到 host，不带凭据）。
func remoteSummary() string {
	out, _, err := runGit("remote", "-v")
	if err != nil {
		return "（读不到）"
	}
	parts := []string{}
	seen := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if strings.Contains(line, "(push)") {
			continue
		}
		f := strings.Fields(line)
		if len(f) < 2 || seen[f[0]] {
			continue
		}
		seen[f[0]] = true
		parts = append(parts, f[0]+"→"+hostOfGitURL(f[1]))
	}
	if len(parts) == 0 {
		return "无远端"
	}
	return strings.Join(parts, ", ")
}

// logGitLimits 把三类时限写成一行（当前生效值 + 对应的环境变量名）。
func logGitLimits() {
	note := "关闭（只靠远端操作超时兜底）"
	if ls := lowSpeedSecs(); ls > 0 {
		note = fmt.Sprintf("低于 1024 B/s 且 %d s 就断（%s）", ls, envGitLowSpeed)
	}
	logInfof("[boot] git 时限：克隆 %s（%s）｜远端操作 %s（%s）｜低速看门狗 %s",
		timeoutNote(cloneTimeout()), envGitCloneTimeout, timeoutNote(remoteTimeout()), envGitRemoteTimeout, note)
}

// credBrief 只说有没有凭据、用户名与限定的 host —— 绝不碰口令 / 令牌。
func credBrief() string {
	credMu.Lock()
	defer credMu.Unlock()
	if gitCredStore == nil {
		return "无"
	}
	return fmt.Sprintf("有（user=%s host=%s）", gitCredStore.Username, orDash(gitCredStore.Host))
}

// opName 把操作种类说成中文：busy 提示里「已经有一个克隆在跑」比「有一个 clone 在跑」好读。
func opName(k string) string {
	switch k {
	case "clone":
		return "克隆"
	case "push":
		return "推送 (push)"
	case "pull":
		return "拉取 (pull)"
	case "fetch":
		return "抓取 (fetch)"
	case "ls-remote":
		return "远端探测 (ls-remote)"
	case "commit":
		return "提交 (commit)"
	case "checkout":
		return "切换分支 (checkout)"
	case "branch":
		return "建分支 (branch)"
	}
	return "Git 操作（" + k + "）"
}

func orDash(s string) string {
	if s == "" {
		return "(当前分支)"
	}
	return s
}

func timeoutNote(to time.Duration) string {
	if to <= 0 {
		return "不限"
	}
	return fmtDurGo(to)
}

// GET /api/git/op-status  远端操作的现场 + 最近结果（克隆的现场另在 /api/git/clone-status）。
// 只读、无参数；不含地址与凭据。
func handleGitOpStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "GET only")
		return
	}
	snap := remoteOps.snapshot()
	if st, ok := cloneProg.activeSince(); ok {
		snap["cloneActive"] = true
		snap["cloneElapsedMs"] = now().Sub(st).Milliseconds()
	} else {
		snap["cloneActive"] = false
	}
	writeJSON(w, http.StatusOK, snap)
}

func safeBranchName(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" || len(s) > 200 {
		return false
	}
	if strings.HasPrefix(s, "-") || strings.Contains(s, "..") || strings.Contains(s, " ") {
		return false
	}
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			continue
		}
		if r >= 0x4e00 && r <= 0x9fff {
			continue
		}
		switch r {
		case '_', '-', '/', '.':
			continue
		}
		return false
	}
	return true
}

// GET /api/git/status
func handleGitStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "GET only")
		return
	}
	// 打开 Git 菜单时先轻量重探一次（只有当前认为是「不是仓库」时才探，几毫秒）：
	// 用户在外面补了 `git init` / 克隆之后，这里就能恢复，不用重启服务。
	reprobeGitRepo()
	if !isGitRepo {
		writeJSON(w, http.StatusOK, map[string]any{"isRepo": false})
		return
	}
	branch, _, _ := runGit("rev-parse", "--abbrev-ref", "HEAD")
	statusOut, _, _ := runGit("status", "--porcelain")
	type change struct {
		Status string `json:"status"`
		File   string `json:"file"`
	}
	changes := []change{}
	// porcelain 每行是「XY + 空格 + 路径」。必须按行切之后再单独处理，
	// 不能先把整段 TrimSpace：首行常常是 " M file" 这种前导空格的状态，
	// 整段一 trim 就把它的 X 列削掉，第二列起就全错位了。
	for _, line := range strings.Split(statusOut, "\n") {
		line = strings.TrimRight(line, "\r")
		if len(line) < 4 {
			continue
		}
		status := strings.TrimSpace(line[:2])
		file := strings.TrimSpace(line[2:])
		if status == "" || file == "" {
			continue
		}
		changes = append(changes, change{Status: status, File: file})
	}
	recent, _, _ := runGit("log", "-5", "--pretty=format:%h %s (%an, %ar)")
	writeJSON(w, http.StatusOK, map[string]any{
		"isRepo":  true,
		"branch":  strings.TrimSpace(branch),
		"changes": changes,
		"recent":  recent,
	})
}

// GET /api/git/branches
func handleGitBranches(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "GET only")
		return
	}
	if !isGitRepo {
		writeErr(w, http.StatusBadRequest, "当前稿件目录不是 Git 仓库")
		return
	}
	out, _, err := runGit("branch", "--format=%(refname:short)")
	if err != nil {
		out, _, _ = runGit("branch")
	}
	var list []string
	for _, b := range strings.Split(out, "\n") {
		b = strings.TrimSpace(b)
		b = strings.TrimPrefix(b, "* ")
		b = strings.TrimPrefix(b, "+ ")
		b = strings.TrimSpace(b)
		if b != "" {
			list = append(list, b)
		}
	}
	if list == nil {
		list = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"branches": list})
}

// POST /api/git/branch  {name, from, checkout}
func handleGitNewBranch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	if !isGitRepo {
		writeErr(w, http.StatusBadRequest, "当前稿件目录不是 Git 仓库")
		return
	}
	var req struct {
		Name     string `json:"name"`
		From     string `json:"from"`
		Checkout bool   `json:"checkout"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if !safeBranchName(req.Name) {
		writeErr(w, http.StatusBadRequest, "分支名不合法（允许 中英文/数字/_-/. ，不能含空格或 ..）")
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.From != "" {
		if !safeBranchName(req.From) {
			writeErr(w, http.StatusBadRequest, "基点分支名不合法")
			return
		}
		req.From = strings.TrimSpace(req.From)
	}
	args := []string{"branch", req.Name}
	if req.From != "" {
		args = append(args, req.From)
	}
	// 建分支与（可选的）切换是**一次**操作：中途放开锁就会让另一个人的 push 挤进来。
	res := localGitOp("branch", req.Name, func() gitRunResult {
		if _, eerr, err := runGit(args...); err != nil {
			return gitRunResult{eerr: eerr, err: err}
		}
		if !req.Checkout {
			return gitRunResult{}
		}
		out, eerr, err := runGit("checkout", req.Name)
		return gitRunResult{out: out, eerr: eerr, err: err, prefix: "分支已创建，但切换失败: "}
	})
	if res.err != nil {
		if res.status != 0 {
			writeJSON(w, res.status, map[string]any{"error": res.msg, "category": res.category})
			return
		}
		respondGitFailure(w, res.eerr, res.out, res.prefix)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "branch": req.Name})
}

// POST /api/git/checkout  {name}
func handleGitCheckout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	if !isGitRepo {
		writeErr(w, http.StatusBadRequest, "当前稿件目录不是 Git 仓库")
		return
	}
	var req struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if !safeBranchName(req.Name) {
		writeErr(w, http.StatusBadRequest, "分支名不合法")
		return
	}
	// 与远端操作同一把单飞锁：checkout 换的是工作树，同时跑一次提交或推送会互相抢 index.lock。
	res := localGitOp("checkout", req.Name, func() gitRunResult {
		out, eerr, err := runGit("checkout", req.Name)
		return gitRunResult{out: out, eerr: eerr, err: err}
	})
	if res.err != nil {
		if res.status != 0 {
			writeJSON(w, res.status, map[string]any{"error": res.msg, "category": res.category})
			return
		}
		respondGitFailure(w, res.eerr, res.out, "")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "output": strings.TrimSpace(res.out + res.eerr)})
}

// POST /api/git/commit  {message, files, all}
func handleGitCommit(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	if !isGitRepo {
		writeErr(w, http.StatusBadRequest, "当前稿件目录不是 Git 仓库")
		return
	}
	var req struct {
		Message string   `json:"message"`
		Files   []string `json:"files"`
		All     bool     `json:"all"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	req.Message = strings.TrimSpace(req.Message)
	if req.Message == "" {
		writeErr(w, http.StatusBadRequest, "提交信息不能为空")
		return
	}
	// files 是直达 `git add --` 的参数，先按 git 自己的语法过一遍（见 safeGitPathspec）。
	for _, f := range req.Files {
		if why := safeGitPathspec(f); why != "" {
			writeErr(w, http.StatusBadRequest, "文件路径不合法（"+why+"）："+f)
			return
		}
	}
	// add 与 commit 是**一次**操作：中间放开锁会让另一个人的 push / checkout 挤进来，
	// 结果是「add 的是 A 的工作树、commit 的是 B 的」这种最难查的错。
	res := localGitOp("commit", "", func() gitRunResult {
		if req.All || len(req.Files) == 0 {
			if _, eerr, err := runGit("add", "-A"); err != nil {
				return gitRunResult{eerr: eerr, err: err}
			}
		} else {
			addArgs := append([]string{"add", "--"}, req.Files...)
			if _, eerr, err := runGit(addArgs...); err != nil {
				return gitRunResult{eerr: eerr, err: err}
			}
		}
		// 提交身份：设过就用 `-c` 带上（只作用于这一条命令，不写盘、不改配置），
		// 没设过就交给 git 自己（仓库 local / 全局配置 —— 容器里通常什么都没有，于是 git 报 identity，
		// 下面接住并给一份能照着做的中文指引，而不是把 "root@079ffc90967f.(none)" 这种天书丢给用户）。
		out, eerr, err := runGit(append(identityArgs(), "commit", "-m", req.Message)...)
		prefix := ""
		if err != nil {
			if _, category := gitFailure(capGitOut(eerr), capGitOut(out)); category == "identity" {
				prefix = "git 不知道这条提交算谁的（缺少提交身份）。请在 Git 菜单的「提交身份…」里填 user.name 与 user.email，" +
					"或在服务器上给这个仓库执行 git config user.name / user.email；容器里也可以用环境变量 " +
					envGitName + " / " + envGitEmail + "。下面是 git 的原话：\n"
			}
		}
		return gitRunResult{out: out, eerr: eerr, err: err, prefix: prefix}
	})
	if res.err != nil {
		if res.status != 0 {
			writeJSON(w, res.status, map[string]any{"error": res.msg, "category": res.category})
			return
		}
		respondGitFailure(w, res.eerr, res.out, res.prefix)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "output": strings.TrimSpace(res.out)})
}

// safeGitPathspec 校验提交接口里的文件路径。我们从不拼 shell（参数是 argv 直传给 git），
// 但 git 自己有一套 pathspec magic，值得挡在这里：
//   - 以 `-` 开头会被 `git add` 当成选项（`-A` / `--all` 这种，等于偷偷把「只提交这些文件」变成「提交全部」）；
//   - 以 `:` 开头是 pathspec magic（`:/绝对`、`:(glob,top)`），`!` 开头是取反匹配（`:(exclude)` 的简写）；
//   - `.` / `..` 段会指到仓库之外（resolve 管的是 HTTP 路径，管不到 git 的参数）；
//   - 含 CR / LF / NUL 会破坏参数与后续匹配；空串与超长（>1024 B）同样不收。
//
// 返回空串表示合法，否则返回不合法的原因（直接拼给用户看）。
func safeGitPathspec(p string) string {
	if p == "" {
		return "不能为空"
	}
	if len(p) > 1024 {
		return "超过 1024 字节"
	}
	if strings.ContainsAny(p, "\r\n\x00") {
		return "不能含换行或 NUL"
	}
	if strings.HasPrefix(p, "-") || strings.HasPrefix(p, ":") || strings.HasPrefix(p, "!") || strings.HasPrefix(p, "/") {
		return "不能以 - : ! 或 / 开头（git 会把它当成选项、pathspec magic，或仓库绝对路径）"
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." || seg == "." {
			return "必须是仓库内的相对路径（不接受 . 或 .. 段）"
		}
	}
	return ""
}

// ---------------- GET /api/git/diff：单个稿件文件的 unified diff（只读） ----------------
//
// 给网页上「Git 改动文件」列表用：点一行就看这一个文件的 diff。三条口径：
//   - 这是**只读**操作：不进单飞锁（remoteOps / localGitOp）、不加硬超时。那套护栏是给
//     「会改仓库 / 会走网络」的命令准备的；diff 两条都不碰，也不产生任何写入。
//   - 未跟踪文件在 `git status --porcelain` 里是 `??`，git 对它不出 diff，服务端自己拼
//     一份「全是新增」的（见 untrackedDiff）。
//   - 正文一定先过 redactCred（与 capGitOut 那条链同一口径：藏在 URL 里的令牌不能外泄），
//     再按 maxGitDiffBytes 截断并置 truncated。

// maxGitDiffBytes 是一次 diff 响应的正文上限（200 KiB）。
// 界面一次只看一个文件，再大只是把浏览器卡住；超出按字节截断，bytes 给的是**截断前**的
// 真实字节数，前端据此说「这次没看全」而不是让用户以为这就是全部改动。
const maxGitDiffBytes = 200 << 10

// gitDiffTargetHead / gitDiffTargetIndex 是响应里 target 字段的两个取值，也是对外契约的一部分：
// 前端的标题要写「a.md · 与上一次提交比对」还是「a.md · 与暂存区比对」，靠的就是它。
// 刻意不写成 "a.md:HEAD" 那种混着文件名的形式 —— file 字段必须始终是纯稿件相对路径。
const (
	gitDiffTargetHead  = "HEAD"  // 工作区 vs 上一次提交（git diff）
	gitDiffTargetIndex = "INDEX" // 工作区 vs 暂存区（git diff --cached）
)

// gitStatusUntracked 看 `git status --porcelain -- <pathspec>` 里有没有未跟踪行（`??`）。
// 必须按行扫：porcelain 每行是「XY + 空格 + 路径」，整段先 TrimSpace 会把首行 " M x" 的
// 前导空格削掉（handleGitStatus 里同一个坑，注释也写在那儿）。
func gitStatusUntracked(out string) bool {
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(strings.TrimRight(line, "\r"), "??") {
			return true
		}
	}
	return false
}

// untrackedDiff 给未跟踪文件拼一份「全是新增」的 unified diff：
//
//	--- /dev/null
//	+++ b/<path>
//	@@ -0,0 +1,N @@
//	+<每一行>
//
// 为什么要服务端自己拼：这个文件从没进过索引，`git diff -- 新文件` 一个字都不出，
// 可它在 `git status` 里确实是一条改动 —— 列表里点开就是一片空白。
//
// N 按行算：切分点是 \n，**末尾没有换行的那一段也算一行**（git 自己也是这么数的）。
// 文件末尾没有换行时，照 git 的做法在最后一行后面补一行 `\ No newline at end of file`：
// 不去替用户把换行补上（那等于悄悄改了稿件，diff 与盘上的文件就对不上了），
// 也不省掉这一行（省掉之后前端会把最后一行当成完整行，照着它回写就多出一个字节）。
// 空文件没有任何行可加：git 对「新增的空文件」也正是只给两个文件头、不给 @@ 段，这里一致。
func untrackedDiff(rel, data string) string {
	var b strings.Builder
	b.WriteString("--- /dev/null\n+++ b/")
	b.WriteString(rel)
	if data == "" {
		b.WriteString("\n")
		return b.String()
	}
	lines := strings.Split(data, "\n")
	if last := len(lines) - 1; lines[last] == "" {
		lines = lines[:last] // 末尾那个换行不算「多出来的一行」
	}
	b.WriteString("\n@@ -0,0 +1,")
	b.WriteString(strconv.Itoa(len(lines)))
	b.WriteString(" @@\n")
	for _, ln := range lines {
		b.WriteString("+")
		b.WriteString(ln)
		b.WriteString("\n")
	}
	if !strings.HasSuffix(data, "\n") {
		b.WriteString("\\ No newline at end of file\n")
	}
	return b.String()
}

// capDiffBytes 按字节上限截断 diff 文本，**保留头部**：diff 从上往下读才有意义。
// 这与 capGitOut「保留尾部」正好相反 —— 那份是命令输出，结论在最后；这份是内容，开头才是上下文。
//
// 截断点若落在 UTF-8 多字节字符中间就整字符丢掉：退法与 annotationTruncateReadable 一样
// （s[cut] 是第一个被丢掉的字节，若它是延续字节 10xxxxxx 就往左退到字符边界）。
// 半截字符到前端是乱码，而且会把不合法的 UTF-8 写进 JSON。
func capDiffBytes(s string, max int) (string, bool) {
	if len(s) <= max {
		return s, false
	}
	cut := max
	for cut > 0 && s[cut] >= 0x80 && s[cut] < 0xC0 {
		cut--
	}
	return s[:cut], true
}

// gitDiffBody 组装成功响应体。这十个字段就是对外契约，集中一处，免得两条出口各写歪一次。
// 参数名用 size：包里有 bytes 这个 import，别再把它遮住。
// truncatedBytes 单独给出来，是为了让界面能直接说「另有 N 字节没显示」——
// 只给 bytes（截断前全量）的话，客户端还得自己按 UTF-8 数 diff 的字节数才能算出差额。
func gitDiffBody(rel, target string, staged, untracked, binary, truncated bool, size int, diff string) map[string]any {
	skipped := 0
	if truncated {
		skipped = size - len(diff)
	}
	return map[string]any{
		"ok":             true,
		"file":           rel, // 永远是纯稿件相对路径，不拼 :HEAD / :INDEX
		"target":         target,
		"staged":         staged,
		"untracked":      untracked,
		"binary":         binary,
		"truncated":      truncated,
		"bytes":          size,
		"truncatedBytes": skipped,
		"diff":           diff,
	}
}

// GET /api/git/diff?path=<稿件相对路径>&staged=<0|1>   （staged 缺省 0，只认 "1"，别的写法按 0）
//
// 守卫顺序与其余 git 接口一致：方法 → 是否 Git 仓库 → 参数。
// path 走文件接口那套现成守卫（resolve / 保留目录 / 根外符号链接），之后再加两道 git 自己的：
// safeGitPathspec 挡住 `:(exclude)…`、`!x` 这类 pathspec magic（resolve 管的是 HTTP 路径，管不到它），
// 真正交给 git 的 pathspec 再带 `:(literal)` 前缀，免得 `*.md` 这样的写法把别的文件的 diff 也捞进来。
//
// 没有改动就是 diff:""，仍然 200（列表里点一个没改动的文件不算错）。
// 成功形状固定为
//
//	{"ok":true,"file":"a.md","target":"HEAD","staged":false,"untracked":false,
//	 "binary":false,"truncated":false,"bytes":0,"diff":""}
//
// file 只放稿件相对路径；「与谁比对」在 target（HEAD / INDEX）里，前端标题照它显示。
// git 命令失败不自造状态码，一律走 respondGitFailure → classifyGit 的分类表（响应带 category）。
func handleGitDiff(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "GET only")
		return
	}
	if !isGitRepo {
		writeErr(w, http.StatusBadRequest, "当前稿件目录不是 Git 仓库")
		return
	}
	// 先把分隔符与两侧空白定成 git 认的样子：resolve 内部也是这么算 abs 的，
	// 这样「回给前端的 file」「交给 git 的 pathspec」「diff 头里的 b/<path>」是同一个字符串。
	rel := strings.TrimSpace(strings.ReplaceAll(r.URL.Query().Get("path"), "\\", "/"))
	if rel == "" {
		writeErr(w, http.StatusBadRequest, "missing ?path=")
		return
	}
	abs, err := resolve(rel)
	if err != nil {
		logWarnf("[git] 拒绝越界 diff 路径 %q（来自 %s）：%v", redactCred(rel), clientIP(r), err)
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if inReservedDir(abs) {
		logWarnf("[git] 拒绝取保留目录的 diff %q（来自 %s）", rel, clientIP(r))
		writeErr(w, http.StatusBadRequest, "reserved path")
		return
	}
	if target, bad := symlinkEscape(abs); bad {
		logWarnf("[git] 拒绝经符号链接越界取 diff %q（解析到根外 %s，来自 %s）", redactCred(rel), target, clientIP(r))
		writeErr(w, http.StatusBadRequest, "path escapes root")
		return
	}
	if why := safeGitPathspec(rel); why != "" {
		writeErr(w, http.StatusBadRequest, "文件路径不合法（"+why+"）："+rel)
		return
	}
	// 稿件在盘上不存在 → 404（与标注接口同一句文案）。这一步也保证后面不会把
	// 「目录里根本没有的东西」交给 git。
	if _, err := os.Stat(abs); err != nil {
		writeErr(w, http.StatusNotFound, "manuscript not found")
		return
	}
	staged := r.URL.Query().Get("staged") == "1"
	target := gitDiffTargetHead // 缺省：工作区 vs 上一次提交
	if staged {
		target = gitDiffTargetIndex // 工作区 vs 暂存区
	}
	pathspec := ":(literal)" + rel

	// 一次 status 把「未跟踪 / 已跟踪」分开：未跟踪的那条路 git 不出 diff，得自己拼。
	statusOut, statusErr, err := runGit("status", "--porcelain", "--", pathspec)
	if err != nil {
		respondGitFailure(w, statusErr, statusOut, "")
		return
	}
	untracked := gitStatusUntracked(statusOut)
	var raw string
	if untracked {
		data, rerr := os.ReadFile(abs)
		if rerr != nil {
			// stat 之后才读不动（被删掉 / 没权限）：按 /api/file GET 的口径给 404，不另造状态码。
			writeErr(w, http.StatusNotFound, "manuscript not found")
			return
		}
		raw = string(data)
	} else {
		args := []string{"diff", "--", pathspec}
		if staged {
			args = []string{"diff", "--cached", "--", pathspec}
		}
		out, eerr, derr := runGit(args...)
		if derr != nil {
			respondGitFailure(w, eerr, out, "")
			return
		}
		raw = out
	}
	if strings.IndexByte(raw, 0) >= 0 {
		// 内容里有 NUL 就按二进制处理（与 git 的判断口径一致）：这种字节塞不进 JSON 正文，
		// 只给真实字节数，让前端说「这是二进制文件」。
		writeJSON(w, http.StatusOK, gitDiffBody(rel, target, staged, untracked, true, false, len(raw), ""))
		return
	}
	if untracked {
		raw = untrackedDiff(rel, raw)
	}
	safe := redactCred(raw) // 脱敏一定在分类、截断与写出之前（见文件头那条顺序硬要求）
	diff, truncated := capDiffBytes(safe, maxGitDiffBytes)
	writeJSON(w, http.StatusOK, gitDiffBody(rel, target, staged, untracked, false, truncated, len(safe), diff))
}

// GET /api/git/cred-status  当前是否已加载凭据（只回显用户名 / host，绝不回显密码）
func handleGitCredStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "GET only")
		return
	}
	writeJSON(w, http.StatusOK, credPublic())
}

// badCredField 检查凭据三件里有没有带会破坏 git credential 协议的字符。
// 那份协议是**按行**传值的（helper 输出 `username=…\npassword=…`），用户名或口令里带 CR/LF
// 就会把一条记录劈成两半：后半截被当成别的字段，轻则认证莫名失败，重则口令少一截还照样发出去。
// NUL 也不许（它在 C 侧的字符串里就是结尾）。返回空串表示没问题，否则返回给用户的那句话。
// 环境变量预置那一路（JUST_EDIT_GIT_USER / _PASS）走的是同一个检查，见 main.go。
func badCredField(user, pass, host string) string {
	for _, f := range []struct{ name, val string }{{"用户名", user}, {"密码 / Token", pass}, {"host", host}} {
		if strings.ContainsAny(f.val, "\r\n\x00") {
			return f.name + "里不能含换行或 NUL（git 的凭据协议是按行传值的）"
		}
	}
	return ""
}

// POST /api/git/cred  {username,password,host}  手动登录：凭据只存内存，不落盘
// 凭据是本进程内存态，与「稿件目录是不是 Git 仓库」无关，所以这里没有 isGitRepo 守卫
// （与 cred-status / cred-clear 同口径：非仓库也能先设好凭据，再指向某个仓库使用）。
func handleGitCredSet(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
		Host     string `json:"host"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	req.Username = strings.TrimSpace(req.Username)
	req.Host = strings.TrimSpace(req.Host)
	if req.Username == "" || req.Password == "" {
		writeErr(w, http.StatusBadRequest, "用户名与密码 / Token 均不能为空")
		return
	}
	if len(req.Password) > 8192 {
		writeErr(w, http.StatusBadRequest, "密码 / Token 过长（上限 8192 字节）")
		return
	}
	if bad := badCredField(req.Username, req.Password, req.Host); bad != "" {
		writeErr(w, http.StatusBadRequest, bad)
		return
	}
	credMu.Lock()
	gitCredStore = &gitCred{Username: req.Username, Password: req.Password, Host: req.Host, SetAt: now()}
	credMu.Unlock()
	logInfof("git credentials loaded in memory (user=%s host=%s)", req.Username, req.Host)
	writeJSON(w, http.StatusOK, credPublic())
}

// POST /api/git/cred-clear  清除内存中的凭据
func handleGitCredClear(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	credMu.Lock()
	fromEnv := gitCredStore != nil && gitCredStore.FromEnv
	gitCredStore = nil
	credMu.Unlock()
	msg := "已清除（凭据本就只在内存中，不涉磁盘）"
	if fromEnv {
		msg = "已在本次运行中清除；若要彻底移除，请取消环境变量 " + helperEnvUser + " / " + helperEnvPass
	}
	logInfof("git credentials cleared from memory")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "note": msg})
}

// GET /api/git/remotes  远端列表（URL 里的账号 / 令牌一律脱敏）
func handleGitRemotes(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "GET only")
		return
	}
	if !isGitRepo {
		writeJSON(w, http.StatusOK, map[string]any{"remotes": []map[string]string{}})
		return
	}
	out, _, _ := runGit("remote", "-v")
	list := []map[string]string{}
	seen := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if strings.Contains(line, "(push)") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 || seen[fields[0]] {
			continue
		}
		seen[fields[0]] = true
		list = append(list, map[string]string{"name": fields[0], "url": redactCred(fields[1])})
	}
	writeJSON(w, http.StatusOK, map[string]any{"remotes": list})
}

// POST /api/git/fetch  {remote, prune}
func handleGitFetch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	if !isGitRepo {
		writeErr(w, http.StatusBadRequest, "当前稿件目录不是 Git 仓库")
		return
	}
	var req struct {
		Remote string `json:"remote"`
		Prune  bool   `json:"prune"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	args := []string{"fetch"}
	if req.Prune {
		args = append(args, "--prune")
	}
	remote := ""
	if rn := strings.TrimSpace(req.Remote); rn != "" {
		if !safeRemoteName(rn) {
			writeErr(w, http.StatusBadRequest, "远端名不合法（允许 中英文/数字/_-.）")
			return
		}
		remote = rn
		args = append(args, remote)
	}
	respondRemoteResult(w, remoteGitRun("fetch", remote, "", args...))
}

// POST /api/git/pull  {remote, branch, rebase}
func handleGitPull(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	if !isGitRepo {
		writeErr(w, http.StatusBadRequest, "当前稿件目录不是 Git 仓库")
		return
	}
	var req struct {
		Remote string `json:"remote"`
		Branch string `json:"branch"`
		Rebase bool   `json:"rebase"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	remote := strings.TrimSpace(req.Remote)
	if !safeRemoteName(remote) {
		writeErr(w, http.StatusBadRequest, "远端名不合法（允许 中英文/数字/_-.）")
		return
	}
	args := []string{"pull"}
	if req.Rebase {
		args = append(args, "--rebase")
	}
	args = append(args, remote)
	branch := ""
	if b := strings.TrimSpace(req.Branch); b != "" {
		if !safeBranchName(b) {
			writeErr(w, http.StatusBadRequest, "分支名不合法")
			return
		}
		branch = b
		args = append(args, branch)
	}
	respondRemoteResult(w, remoteGitRun("pull", remote, branch, args...))
}

// POST /api/git/push  {remote, branch, setUpstream}
func handleGitPush(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	if !isGitRepo {
		writeErr(w, http.StatusBadRequest, "当前稿件目录不是 Git 仓库")
		return
	}
	var req struct {
		Remote      string `json:"remote"`
		Branch      string `json:"branch"`
		SetUpstream bool   `json:"setUpstream"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	remote := strings.TrimSpace(req.Remote)
	if !safeRemoteName(remote) {
		writeErr(w, http.StatusBadRequest, "远端名不合法（允许 中英文/数字/_-.）")
		return
	}
	args := []string{"push"}
	if req.SetUpstream {
		args = append(args, "--set-upstream")
	}
	args = append(args, remote)
	branch := ""
	if b := strings.TrimSpace(req.Branch); b != "" {
		if !safeBranchName(b) {
			writeErr(w, http.StatusBadRequest, "分支名不合法")
			return
		}
		branch = b
		args = append(args, branch)
	}
	respondRemoteResult(w, remoteGitRun("push", remote, branch, args...))
}

// POST /api/git/ls-remote  {remote}  验证凭据是否可用（相当于一次"登录测试"）
func handleGitLsRemote(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	if !isGitRepo {
		writeErr(w, http.StatusBadRequest, "当前稿件目录不是 Git 仓库")
		return
	}
	var req struct {
		Remote string `json:"remote"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	remote := strings.TrimSpace(req.Remote)
	if !safeRemoteName(remote) {
		writeErr(w, http.StatusBadRequest, "远端名不合法（允许 中英文/数字/_-.）")
		return
	}
	res := remoteGitRun("ls-remote", remote, "", "ls-remote", "--heads", remote)
	if res.err != nil {
		if res.status != 0 { // busy / timeout：正文与 category 由 remoteGitRun 定好了
			writeJSON(w, res.status, map[string]any{"error": res.msg, "category": res.category})
			return
		}
		// 正文只取 stderr：stdout 的噪声不外泄（脱敏 + 截断在 respondGitFailure 里完成）。
		respondGitFailure(w, res.eerr, "", "")
		return
	}
	branches := []string{}
	for _, line := range strings.Split(strings.TrimSpace(res.out), "\n") {
		parts := strings.Fields(line)
		if len(parts) == 2 {
			branches = append(branches, strings.TrimPrefix(parts[1], "refs/heads/"))
		}
		if len(branches) >= 200 {
			break
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "remote": remote, "branches": branches})
}

// ---------------- 克隆：把远程仓库装进「当前稿件根目录」本身 ----------------

// safeCloneURL 校验用户填的远程仓库地址，合法就返回去掉两侧空白的地址，不合法返回空串。
//
// 只接受显式的 https:// 与 http://，刻意拒绝：
//
//	file://            会把机器上任意本地仓库拷进稿件目录
//	ext::…             git 的扩展传输能直接执行外部命令（等于远程代码执行）
//	ssh:// 与 scp 式 git@host:path  本程序的凭据路径只走 HTTPS（见 README「Git 登录与凭据」）
//
// 另外拒绝地址里带账号（authority 段出现 @），免得口令溜进日志、界面和 .git/config；
// 也拒绝空白、引号、$、反引号、反斜杠与以 - 开头的值（后者会被 git 当成选项）。
func safeCloneURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || len(s) > 500 || strings.HasPrefix(s, "-") {
		return ""
	}
	if strings.ContainsAny(s, " \t\r\n\"'`$\\") || strings.Contains(s, "..") {
		return ""
	}
	rest := ""
	switch low := strings.ToLower(s); {
	case strings.HasPrefix(low, "https://"):
		rest = s[len("https://"):]
	case strings.HasPrefix(low, "http://"):
		rest = s[len("http://"):]
	default:
		return ""
	}
	authority, _, _ := strings.Cut(rest, "/")
	if authority == "" || strings.Contains(authority, "@") {
		return ""
	}
	return s
}

// undoGitInit 撤销「刚 init 出来的 .git」。只在还没往工作目录写出任何仓库文件之前调用
// （remote add / fetch / branch 这一步失败），撤销后目录回到克隆前的样子，用户可以改了参数再来。
// checkout 那一步失败**不**撤销：仓库已经 init + fetch 好了，留着 .git 用户才能在 Git 菜单里
// 继续 fetch / 切分支 / 拉取，把 .git 删掉只会让现场更难查。
func undoGitInit() string {
	if err := os.RemoveAll(filepath.Join(rootDir, ".git")); err != nil {
		logInfof("撤销 git init 失败（%s）：%v", rootDir, err)
		return "（注意：撤销 .git 失败，请手工检查该目录）"
	}
	return "（已撤销：删除刚创建的 .git，目录回到克隆前）"
}

// chooseCloneBranch 从 `git branch -r` 的输出里挑出要检出的分支。
// 优先级：用户指定的分支 → 远端默认分支（origin/HEAD -> …）→ 唯一的分支；
// 挑不出来时返回空串 + 一句给人看的中文说明（分支名一定在 heads 里，不会带奇怪字符）。
func chooseCloneBranch(listOut, remote, want string) (string, string) {
	var heads []string
	def := ""
	for _, line := range strings.Split(listOut, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || !strings.HasPrefix(line, remote+"/") {
			continue
		}
		name := strings.TrimPrefix(line, remote+"/")
		if i := strings.Index(name, "->"); i >= 0 { // origin/HEAD -> origin/main 这种符号行
			tgt := strings.TrimSpace(name[i+2:])
			if strings.HasPrefix(tgt, remote+"/") {
				def = strings.TrimPrefix(tgt, remote+"/")
			}
			continue
		}
		heads = append(heads, name)
	}
	if want != "" {
		for _, n := range heads {
			if n == want {
				return n, "按指定分支检出：" + n
			}
		}
		return "", fmt.Sprintf("远端没有分支 %q（可选：%s）", want, strings.Join(heads, ", "))
	}
	if def != "" {
		for _, n := range heads {
			if n == def {
				return def, "按远端默认分支检出：" + def
			}
		}
	}
	if len(heads) == 0 {
		return "", "远端没有任何分支，克隆不了"
	}
	if len(heads) == 1 {
		return heads[0], "远端只有一个分支：" + heads[0]
	}
	return "", "远端有多个分支，请指定要克隆哪一个：" + strings.Join(heads, ", ")
}

// cloneOutcome 是一次克隆的结果：output 是累积的 git 输出，status 为 0 表示成功；
// 失败时 status/msg 给出该回的状态码与中文前缀，failure 是最后一步 git 的 stderr（可能为空）。
type cloneOutcome struct {
	output  string
	failure string
	status  int
	msg     string
	branch  string
	rolled  bool // 是否撤销过 .git（写进输出，让用户看得见现场）
}

func (o cloneOutcome) ok() bool { return o.status == 0 }

// stepText 把一步 git 的 stdout / stderr 折进累积输出里。
func stepText(out, eerr string) string {
	s := strings.TrimSpace(out + "\n" + eerr)
	if s == "" {
		return "\n"
	}
	return s + "\n"
}

// cloneIntoRoot 把 url 克隆进 rootDir 本身 —— **.git 直接落在根目录**，不会多套一层与仓库同名的子目录。
//
// 为什么不直接 `git clone url .`：稿件根目录几乎一定已经有内容（还有启动时自动建的 .just-edit/），
// git 会当场拒绝「目标目录非空」。这里用等价的四步：
//
//	git init → git remote add <remote> <url> → git fetch <remote> → git checkout -b <分支> --track <remote>/<分支>
//
// 这样既保证 .git 在根目录，又保住已有稿件：真要检出的文件与目录里已有文件同名，
// git 会拒绝检出并列出清单（409 / conflict），而不是悄悄把用户的稿子盖掉。
// fetch 走带凭据的那条路（runGitAuth），所以网页里配好的账户对克隆同样生效。
func cloneIntoRoot(url, remote, branch string) cloneOutcome {
	var res cloneOutcome
	fail := func(status int, msg, failure string) cloneOutcome {
		res.status, res.msg, res.failure = status, msg, failure
		return res
	}
	// 还没往工作目录写出任何仓库文件 → 撤销 .git，现场回到克隆前。
	rolledFail := func(msg, out, eerr string) cloneOutcome {
		note := undoGitInit()
		res.rolled = true
		return fail(gitStatusForFailure(eerr, out), msg+note, capGitOut(eerr))
	}
	// 超时（网络卡死的典型形态）单独一条路：状态 504，文案里带上限时长与怎么调，
	// 而不是含糊的「失败」—— 用户最需要知道的是「它到底还在不在跑、要不要再等」。
	failStep := func(what, out, eerr string, err error) cloneOutcome {
		if errors.Is(err, context.DeadlineExceeded) {
			note := undoGitInit()
			res.rolled = true
			return fail(http.StatusGatewayTimeout, what+"超时："+err.Error()+note, capGitOut(eerr))
		}
		return rolledFail(what+"失败：", out, eerr)
	}

	out, eerr, err := cloneStepRun("init", false, "init")
	res.output += stepText(out, eerr)
	if err != nil {
		return fail(gitStatusForFailure(eerr, out), "git init 失败："+err.Error(), capGitOut(eerr))
	}

	out, eerr, err = cloneStepRun("配置远端", false, "remote", "add", remote, url)
	res.output += stepText(out, eerr)
	if err != nil {
		return failStep("配置远端", out, eerr, err)
	}

	// --progress：git 只有在「不写进度就没人看」的终端上才默认输出百分比，
	// 我们收的是管道，必须显式要，否则前端什么都看不到。
	out, eerr, err = cloneStepRun("抓取远端", true, "fetch", "--prune", "--progress", remote)
	res.output += stepText(out, eerr)
	if err != nil {
		return failStep("抓取远端", out, eerr, err)
	}

	listed, lerr, err := cloneStepRun("读取分支", false, "branch", "-r")
	res.output += stepText(listed, lerr)
	if err != nil {
		return failStep("读取远端分支", listed, lerr, err)
	}

	name, note := chooseCloneBranch(listed, remote, branch)
	res.output += note + "\n"
	if name == "" {
		res.rolled = true
		return fail(http.StatusBadRequest, "选不出要检出的分支："+note+undoGitInit(), "")
	}
	res.branch = name

	out, eerr, err = cloneStepRun("检出", false, "checkout", "-b", name, "--track", remote+"/"+name)
	res.output += stepText(out, eerr)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			// 与「检出被同名文件挡住」同一策略：留着 .git，用户还能在 Git 菜单里继续处理。
			return fail(http.StatusGatewayTimeout,
				"检出 "+name+" 超时："+err.Error()+"（.git 保留，可在 Git 菜单里继续处理）", capGitOut(eerr))
		}
		// 不撤销：仓库已经 init + fetch 好了，留着 .git 用户才能在 Git 菜单里继续 fetch / 切换。
		return fail(gitStatusForFailure(eerr, out), "检出 "+name+" 失败（目录里可能已有同名文件；.git 保留，可在 Git 菜单里继续处理）：", capGitOut(eerr))
	}
	isGitRepo = true
	logInfof("git clone: %s → %s（分支 %s，remote=%s）", url, rootDir, name, remote)
	return res
}

// gitStatusForFailure 对一步 git 的输出做分类（先脱敏再分类，与 respondGitFailure 同一口径）。
func gitStatusForFailure(eerr, out string) int {
	status, _ := gitFailure(capGitOut(strings.ToLower(eerr)), capGitOut(strings.ToLower(out)))
	return status
}

// POST /api/git/clone  {url, branch?, remote?}
// 只有「当前目录不是仓库」时才允许；已经存在 .git（哪怕启动时没探测到）一律拒绝，绝不覆盖。
func handleGitClone(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	if isGitRepo {
		writeErr(w, http.StatusConflict, "当前稿件目录已经是 Git 仓库（克隆只在非仓库目录启用）")
		return
	}
	var req struct {
		URL    string `json:"url"`
		Branch string `json:"branch"`
		Remote string `json:"remote"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	url := safeCloneURL(req.URL)
	if url == "" {
		writeErr(w, http.StatusBadRequest, "仓库地址不合法：只支持 http(s):// 的完整地址，且不要在地址里带账号或口令")
		return
	}
	remote := strings.TrimSpace(req.Remote)
	if remote == "" {
		remote = "origin"
	}
	if !safeRemoteName(remote) {
		writeErr(w, http.StatusBadRequest, "远端名不合法（允许 中英文/数字/_-.）")
		return
	}
	branch := strings.TrimSpace(req.Branch)
	if branch != "" && !safeBranchName(branch) {
		writeErr(w, http.StatusBadRequest, "分支名不合法")
		return
	}
	if _, err := os.Stat(filepath.Join(rootDir, ".git")); err == nil {
		writeErr(w, http.StatusConflict, "当前目录下已经有一个 .git（可能上次操作中断，或在外部 git init 过），本接口不会覆盖它")
		return
	}
	// 一次只允许一个 Git 操作：克隆的进度状态是共享的，两个并发操作会让界面显示出一锅粥的数字，
	// git 自己也会为了 index.lock 打架。
	if k, d, busy := activeGitWork(); busy {
		writeErr(w, http.StatusConflict, fmt.Sprintf("已经有一个%s在跑（已用 %s），等它结束再克隆（现场见 /api/git/clone-status 与 /api/git/op-status）", opName(k), fmtDurGo(d)))
		return
	}
	if !cloneProg.begin(cloneTimeout().Milliseconds()) {
		writeErr(w, http.StatusConflict, "已经有一个克隆在跑（看 /api/git/clone-status），等它结束再试")
		return
	}
	cloneStart := now()
	res := cloneIntoRoot(url, remote, branch)
	clonePhase := cloneProg.lastPhase() // 结束前取最后一步：界面上要能回答「它停在哪一步」
	if res.ok() {
		cloneProg.finish("")
		remoteOps.record("clone", remote, res.branch, cloneStart, clonePhase, true, http.StatusOK, "", "")
	} else {
		cloneProg.finish(strings.TrimSpace(res.msg + " " + res.failure))
		_, cat := gitFailure(capGitOut(res.failure), capGitOut(res.output))
		remoteOps.record("clone", remote, res.branch, cloneStart, clonePhase, false, res.status, cat, tailOneLine(res.msg+" "+res.failure, 300))
		logWarnf("[git] 克隆失败（%s / %d）：%s", cat, res.status, tailOneLine(res.msg+" "+res.failure, 400))
	}
	if !res.ok() {
		if res.failure == "" {
			writeErr(w, res.status, res.msg)
			return
		}
		respondGitFailure(w, res.failure, res.output, res.msg)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "branch": res.branch, "remote": remote, "isRepo": true,
		"output": capGitOut(res.output),
	})
}

// GET /api/git/clone-status  克隆进度，供对话框轮询。
// 只读、无参数；不含仓库地址（地址里可能有用户粘贴的凭据痕迹），只报阶段 / 百分比 / 最近输出。
func handleGitCloneStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "GET only")
		return
	}
	writeJSON(w, http.StatusOK, cloneProg.snapshot())
}
