// Git：内存态凭据 + 本程序自充的一次性 credential helper + 状态 / 分支 / 提交 / 远端接口。

package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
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
func credPublic() map[string]any {
	credMu.Lock()
	defer credMu.Unlock()
	if gitCredStore == nil {
		return map[string]any{"configured": false, "isRepo": isGitRepo}
	}
	src := "memory"
	if gitCredStore.FromEnv {
		src = "env"
	}
	return map[string]any{
		"configured": true,
		"isRepo":     isGitRepo,
		"username":   gitCredStore.Username,
		"host":       gitCredStore.Host,
		"source":     src,
		"set_at":     gitCredStore.SetAt.Format(time.RFC3339),
	}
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

func runGit(args ...string) (string, string, error) {
	return runGitAuth(false, args...)
}

// runGitAuth 执行 git 命令；useAuth=true 时挂上一次性凭据助手，把内存里的登录信息喂给 git。
// 所有 git 调用都设 GIT_TERMINAL_PROMPT=0，避免 git 卡在服务器终端的账号/密码提示上。
func runGitAuth(useAuth bool, args ...string) (string, string, error) {
	full := args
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
				full = append([]string{"-c", "credential.helper=", "-c", "credential.helper=" + helper}, args...)
				env = append(env,
					helperEnvUser+"="+c.Username,
					helperEnvPass+"="+c.Password,
					helperEnvHost+"="+c.Host,
				)
			}
		}
	}
	cmd := exec.Command("git", full...)
	cmd.Dir = rootDir
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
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

// respondGitResult 统一返回远端操作（fetch / pull / push）的输出。
func respondGitResult(w http.ResponseWriter, out, eerr string, err error) {
	if err != nil {
		writeErr(w, http.StatusInternalServerError, capGitOut(eerr+"\n"+out))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "output": capGitOut(out + "\n" + eerr)})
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
	for _, line := range strings.Split(strings.TrimSpace(statusOut), "\n") {
		if len(line) < 4 {
			continue
		}
		changes = append(changes, change{
			Status: strings.TrimSpace(line[:2]),
			File:   strings.TrimSpace(line[3:]),
		})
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
	if !isGitRepo {
		writeErr(w, http.StatusBadRequest, "当前稿件目录不是 Git 仓库")
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST only")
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
	if _, eerr, err := runGit(args...); err != nil {
		writeErr(w, http.StatusInternalServerError, strings.TrimSpace(eerr))
		return
	}
	if req.Checkout {
		if _, eerr, err := runGit("checkout", req.Name); err != nil {
			writeErr(w, http.StatusInternalServerError, "分支已创建，但切换失败: "+strings.TrimSpace(eerr))
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "branch": req.Name})
}

// POST /api/git/checkout  {name}
func handleGitCheckout(w http.ResponseWriter, r *http.Request) {
	if !isGitRepo {
		writeErr(w, http.StatusBadRequest, "当前稿件目录不是 Git 仓库")
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST only")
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
	out, eerr, err := runGit("checkout", req.Name)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, strings.TrimSpace(eerr))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "output": strings.TrimSpace(out + eerr)})
}

// POST /api/git/commit  {message, files, all}
func handleGitCommit(w http.ResponseWriter, r *http.Request) {
	if !isGitRepo {
		writeErr(w, http.StatusBadRequest, "当前稿件目录不是 Git 仓库")
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST only")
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
	if req.All || len(req.Files) == 0 {
		if _, eerr, err := runGit("add", "-A"); err != nil {
			writeErr(w, http.StatusInternalServerError, strings.TrimSpace(eerr))
			return
		}
	} else {
		addArgs := append([]string{"add", "--"}, req.Files...)
		if _, eerr, err := runGit(addArgs...); err != nil {
			writeErr(w, http.StatusInternalServerError, strings.TrimSpace(eerr))
			return
		}
	}
	out, eerr, err := runGit("commit", "-m", req.Message)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, strings.TrimSpace(eerr))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "output": strings.TrimSpace(out)})
}

// GET /api/git/cred-status  当前是否已加载凭据（只回显用户名 / host，绝不回显密码）
func handleGitCredStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "GET only")
		return
	}
	writeJSON(w, http.StatusOK, credPublic())
}

// POST /api/git/cred  {username,password,host}  手动登录：凭据只存内存，不落盘
func handleGitCredSet(w http.ResponseWriter, r *http.Request) {
	if !isGitRepo {
		writeErr(w, http.StatusBadRequest, "当前稿件目录不是 Git 仓库")
		return
	}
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
	credMu.Lock()
	gitCredStore = &gitCred{Username: req.Username, Password: req.Password, Host: req.Host, SetAt: now()}
	credMu.Unlock()
	log.Printf("git credentials loaded in memory (user=%s host=%s)", req.Username, req.Host)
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
	log.Printf("git credentials cleared from memory")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "note": msg})
}

// GET /api/git/remotes  远端列表（URL 里的账号 / 令牌一律脱敏）
func handleGitRemotes(w http.ResponseWriter, r *http.Request) {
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
	if !isGitRepo {
		writeErr(w, http.StatusBadRequest, "当前稿件目录不是 Git 仓库")
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST only")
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
	if remote := strings.TrimSpace(req.Remote); remote != "" {
		if !safeRemoteName(remote) {
			writeErr(w, http.StatusBadRequest, "远端名不合法（允许 中英文/数字/_-.）")
			return
		}
		args = append(args, remote)
	}
	out, eerr, err := runGitAuth(true, args...)
	respondGitResult(w, out, eerr, err)
}

// POST /api/git/pull  {remote, branch, rebase}
func handleGitPull(w http.ResponseWriter, r *http.Request) {
	if !isGitRepo {
		writeErr(w, http.StatusBadRequest, "当前稿件目录不是 Git 仓库")
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST only")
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
	if branch := strings.TrimSpace(req.Branch); branch != "" {
		if !safeBranchName(branch) {
			writeErr(w, http.StatusBadRequest, "分支名不合法")
			return
		}
		args = append(args, branch)
	}
	out, eerr, err := runGitAuth(true, args...)
	respondGitResult(w, out, eerr, err)
}

// POST /api/git/push  {remote, branch, setUpstream}
func handleGitPush(w http.ResponseWriter, r *http.Request) {
	if !isGitRepo {
		writeErr(w, http.StatusBadRequest, "当前稿件目录不是 Git 仓库")
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST only")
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
	if branch := strings.TrimSpace(req.Branch); branch != "" {
		if !safeBranchName(branch) {
			writeErr(w, http.StatusBadRequest, "分支名不合法")
			return
		}
		args = append(args, branch)
	}
	out, eerr, err := runGitAuth(true, args...)
	respondGitResult(w, out, eerr, err)
}

// POST /api/git/ls-remote  {remote}  验证凭据是否可用（相当于一次"登录测试"）
func handleGitLsRemote(w http.ResponseWriter, r *http.Request) {
	if !isGitRepo {
		writeErr(w, http.StatusBadRequest, "当前稿件目录不是 Git 仓库")
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST only")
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
	out, eerr, err := runGitAuth(true, "ls-remote", "--heads", remote)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, capGitOut(eerr))
		return
	}
	branches := []string{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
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
