package service

// 为什么：真 CC 的 Bash 工具事件带一组从命令行解析出来的字段（bash_command_class / bash_argv0 /
// bash_subcommand / has_pipe / bashCommandLen / bashCommandFileExtensions / fileExtension）。
// 命令就在 tool_use.input.command 里，我们看得见；照源码的表和规则算，结果与真 CC 一致。
//
// 源码（CC 2.1.302 chunk-hqtnbrjd.js:94625-94810 的 FQ/Sun/_un/Hur，chunk-2jyw98bz.js:30147-30192 的 hz/mGs/GLr）：
// 真 CC 用 tree-sitter 解析命令；我们用一个只认引号、$()/反引号的轻量切分代替，只为找出
// 「第一条简单命令」和「有没有管道」—— 普通命令行两者结果相同，异形脚本（heredoc 里有 | 等）可能偏差。

import (
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode/utf16"
)

// xiuBashCommandClasses 即源码 cun：类别 → argv0 列表。
var xiuBashCommandClasses = map[string][]string{
	"vcs":             {"git", "hg", "svn"},
	"github_cli":      {"gh"},
	"network":         {"curl", "wget", "ssh", "scp", "rsync", "ping", "nc", "dig", "nslookup"},
	"lang_runtime":    {"python", "node", "bun", "deno", "ruby", "perl", "php", "java", "Rscript", "swift", "tsx", "ts-node", "bash", "sh", "zsh", "pwsh"},
	"package_manager": {"npm", "npx", "bunx", "pip", "uv", "uvx", "poetry", "yarn", "pnpm", "cargo", "go", "gradle", "gradlew", "mvn", "nuget", "brew", "apt", "apt-get", "apk", "conda", "gem", "composer", "nix", "nix-shell", "nix-build", "nix-env"},
	"build_test":      {"make", "cmake", "bazel", "tsc", "jest", "vitest", "pytest", "eslint", "prettier", "ruff", "mypy", "vite", "webpack", "nx", "turbo", "xcodebuild", "dotnet", "msbuild", "gcc", "clang", "rustc"},
	"file_read":       {"cat", "head", "tail", "less", "more", "wc", "stat", "file", "strings", "od", "hexdump", "xxd", "base64", "sha256sum", "sha1sum", "md5sum", "shasum", "diff", "cmp", "comm", "readlink", "realpath", "basename", "dirname"},
	"file_search":     {"ls", "find", "fd", "tree", "grep", "egrep", "fgrep", "rg", "ag", "which", "whereis", "locate", "du"},
	"text_transform":  {"sed", "awk", "gawk", "jq", "yq", "cut", "tr", "sort", "uniq", "paste", "column", "fold", "fmt", "rev", "tac", "nl", "expand", "unexpand", "numfmt", "iconv", "xargs"},
	"fs_mutation":     {"mkdir", "touch", "rm", "rmdir", "mv", "cp", "ln", "chmod", "chown", "chgrp", "tar", "zip", "unzip", "gzip", "gunzip", "tee", "install", "truncate", "patch"},
	"shell_builtin":   {"echo", "printf", "cd", "pwd", "export", "source", "true", "false", "test", "sleep", "date", "env", "set", "unset", "read", "exit", "wait", "eval", "exec", "trap", "alias", "type", "seq", "yes", "printenv"},
	"process_system":  {"ps", "pgrep", "pkill", "kill", "killall", "lsof", "netstat", "ss", "df", "free", "uname", "id", "whoami", "hostname", "uptime", "nproc", "top", "htop", "timeout", "nohup", "sudo", "time", "watch", "crontab", "systemctl", "ulimit"},
	"container_infra": {"docker", "docker-compose", "podman", "kubectl", "helm", "terraform", "aws", "gcloud", "gsutil", "az", "vercel", "flyctl", "heroku"},
	"document_media":  {"libreoffice", "soffice", "pandoc", "ffmpeg", "ffprobe", "convert", "magick", "pdftotext", "qpdf"},
	"db_client":       {"sqlite3", "psql", "mysql", "mongosh", "redis-cli", "duckdb"},
	"claude_cli":      {"claude"},
}

// xiuBashClassOrder 即源码 Our 的遍历顺序：同一 argv0 出现在多个类别时（如 timeout/xargs），后者覆盖前者。
var xiuBashClassOrder = []string{"vcs", "github_cli", "network", "lang_runtime", "package_manager", "build_test",
	"file_read", "file_search", "text_transform", "fs_mutation", "shell_builtin", "process_system",
	"container_infra", "document_media", "db_client", "claude_cli"}

// xiuBashArgv0Class 即源码 kXe：argv0 → 类别。
var xiuBashArgv0Class = func() map[string]string {
	out := map[string]string{}
	for _, class := range xiuBashClassOrder {
		for _, argv0 := range xiuBashCommandClasses[class] {
			out[argv0] = class
		}
	}
	return out
}()

// xiuBashAliases 即源码 fun。
var xiuBashAliases = map[string]string{
	"python3": "python", "python2": "python", "pip3": "pip", "nodejs": "node",
	"gmake": "make", "gsed": "sed", "ggrep": "grep", ".": "source",
}

// xiuBashSubcommands 即源码 pun。
var xiuBashSubcommands = map[string][]string{
	"git":     {"status", "diff", "log", "show", "add", "commit", "push", "pull", "fetch", "checkout", "switch", "branch", "merge", "rebase", "stash", "clone", "remote", "tag", "reset", "restore", "rev-parse", "config", "worktree", "cherry-pick", "blame", "grep", "ls-files", "apply", "am", "init", "mv", "rm", "describe", "submodule", "bisect", "revert", "clean", "ls-remote", "symbolic-ref", "merge-base", "cat-file", "format-patch"},
	"gh":      {"pr", "issue", "repo", "run", "workflow", "release", "api", "auth", "search", "gist", "label", "secret", "variable", "codespace", "browse", "status", "extension", "cache"},
	"npm":     {"install", "ci", "run", "test", "start", "build", "exec", "publish", "init", "ls", "list", "view", "outdated", "update", "uninstall", "link", "pack", "audit", "version"},
	"pnpm":    {"install", "add", "run", "test", "exec", "dlx", "build", "update", "remove", "list"},
	"yarn":    {"install", "add", "run", "test", "build", "remove", "upgrade", "workspace", "workspaces", "dlx"},
	"pip":     {"install", "uninstall", "list", "show", "freeze", "download", "wheel", "check", "index"},
	"uv":      {"run", "pip", "sync", "lock", "add", "remove", "venv", "tool", "python", "init", "build", "publish", "tree"},
	"cargo":   {"build", "test", "run", "check", "clippy", "fmt", "add", "install", "update", "doc", "bench", "clean", "publish", "tree", "metadata", "nextest"},
	"go":      {"build", "test", "run", "mod", "get", "vet", "fmt", "install", "generate", "env", "list", "tool", "version", "work"},
	"docker":  {"build", "run", "exec", "ps", "images", "pull", "push", "compose", "logs", "stop", "rm", "rmi", "inspect", "tag", "login", "system", "volume", "network", "cp", "start", "kill"},
	"kubectl": {"get", "describe", "apply", "delete", "logs", "exec", "port-forward", "rollout", "scale", "config", "create", "patch", "edit", "top", "cp", "wait", "annotate", "label", "explain", "api-resources", "version", "cluster-info", "auth", "debug", "events", "diff", "kustomize", "replace", "expose", "run", "set", "cordon", "drain", "taint", "uncordon", "attach", "proxy", "certificate", "completion", "plugin"},
}

// xiuBashGlobalFlagsWithArg 即源码 Nur：找子命令时要连同参数一起跳过的全局选项。
var xiuBashGlobalFlagsWithArg = map[string][]string{
	"git":     {"-C", "-c", "--git-dir", "--work-tree", "--namespace", "--exec-path"},
	"gh":      {"-R", "--repo"},
	"docker":  {"-H", "--host", "--context", "-c", "--config", "-l", "--log-level"},
	"kubectl": {"-n", "--namespace", "--context", "--kubeconfig", "--cluster", "-o"},
	"npm":     {"--prefix", "-w", "--workspace"},
	"cargo":   {"--manifest-path", "--config", "-Z"},
	"go":      {"-C"},
	"uv":      {"--directory", "--project", "--python"},
}

// xiuBashWrappers 即源码 gun：sudo/env/timeout 这类包装命令及其带参选项，剥掉后才是真正的 argv0。
var xiuBashWrappers = map[string][]string{
	"sudo": {"-u", "-g", "-U", "-p", "-C", "-D", "-h", "-r", "-t"}, "doas": {"-u", "-C"},
	"env": {"-u", "-C", "-S", "--unset", "--chdir"}, "time": {"-f", "-o", "--format", "--output"},
	"nice": {"-n", "--adjustment"}, "nohup": {}, "timeout": {"-k", "-s", "--kill-after", "--signal"},
	"command": {}, "builtin": {}, "noglob": {},
	"xargs":      {"-n", "-I", "-P", "-d", "-L", "-s", "-a", "-E", "--max-args", "--max-procs", "--delimiter", "--arg-file", "--replace"},
	"stdbuf":     {"-i", "-o", "-e", "--input", "--output", "--error"},
	"caffeinate": {"-w", "-t"},
}

// xiuBashFileTouchers 即源码 BG：这些命令的非选项参数按文件名取扩展名。
var xiuBashFileTouchers = map[string]bool{"rm": true, "mv": true, "cp": true, "touch": true, "mkdir": true,
	"chmod": true, "chown": true, "cat": true, "head": true, "tail": true, "sort": true, "stat": true,
	"diff": true, "wc": true, "grep": true, "rg": true, "sed": true}

var (
	xiuBashAssignPattern   = regexp.MustCompile(`^[A-Za-z_]\w*=`)
	xiuBashDurationPattern = regexp.MustCompile(`^[0-9.]+[smhd]?$`)
	xiuBashSplitPattern    = regexp.MustCompile(`\s*(?:&&|\|\||[;|])\s*`)
	xiuBashDocExtPattern   = regexp.MustCompile(`\.(csv|docx?|html|json|md|od[pst]|pdf|pptx?|rtf|txt|xlsx?)\b`)
	xiuBashPythonPattern   = regexp.MustCompile(`^python[0-9.]+$`)
	xiuBashPipPattern      = regexp.MustCompile(`^pip[0-9.]+$`)
)

// xiuBashMaxParse 即源码 pI：超长命令不解析，整组报 unparsed。
const xiuBashMaxParse = 10000

// xiuBashFacts 是 tool_use_success 里 Bash 专属的那组字段。空串字段 = 不带。
type xiuBashFacts struct {
	CommandLen     int    // bashCommandLen（JS 字符串长度）
	DocExtensions  string // bashCommandFileExtensions
	FileExtension  string // fileExtension（mGs）
	CommandClass   string // bash_command_class
	Argv0          string // bash_argv0
	Subcommand     string // bash_subcommand
	HasPipe        bool   // has_pipe
	SubcommandSeen bool   // argv0 在 pun 表里才带 bash_subcommand
}

func xiuJSLen(s string) int { return len(utf16.Encode([]rune(s))) }

func xiuBashBasename(s string) string {
	if i := strings.LastIndex(s, "/"); i >= 0 {
		return s[i+1:]
	}
	return s
}

// xiuNodeExtname 复刻 Node 的 path.extname：文件名以点开头且只有那一个点时没有扩展名。
func xiuNodeExtname(p string) string {
	base := xiuBashBasename(strings.TrimRight(p, "/"))
	i := strings.LastIndex(base, ".")
	if i <= 0 {
		return ""
	}
	return base[i:]
}

// xiuFileExtensionTag 即源码 hz()：小写、去点；超过 10 个字符记 other。
func xiuFileExtensionTag(path string) string {
	ext := strings.ToLower(xiuNodeExtname(path))
	if ext == "" || ext == "." {
		return ""
	}
	if tag := ext[1:]; len(tag) <= 10 {
		return tag
	}
	return "other"
}

// xiuBashScan 走一遍命令行：返回顶层第一条简单命令的文本，以及任意层级有没有管道。
func xiuBashScan(cmd string) (first string, hasPipe bool) {
	var b strings.Builder
	depth, done := 0, false
	var quote byte
	for i := 0; i < len(cmd); i++ {
		ch := cmd[i]
		switch {
		case quote != 0:
			if ch == '\\' && quote == '"' && i+1 < len(cmd) {
				i++
				if !done {
					b.WriteByte(ch)
					b.WriteByte(cmd[i])
				}
				continue
			}
			if ch == quote {
				quote = 0
			}
		case ch == '\'' || ch == '"' || ch == '`':
			quote = ch
		case ch == '(':
			depth++
		case ch == ')':
			if depth > 0 {
				depth--
			}
		case ch == '|':
			if i+1 < len(cmd) && cmd[i+1] == '|' {
				i++
			} else {
				hasPipe = true
			}
			if depth == 0 {
				done = true
			}
			continue
		case (ch == ';' || ch == '&' || ch == '\n') && depth == 0:
			// 2>&1 / >&2 这类重定向里的 & 不是命令分隔
			if ch == '&' && i > 0 && cmd[i-1] == '>' {
				break
			}
			done = true
			continue
		}
		if !done {
			b.WriteByte(ch)
		}
	}
	// 子 shell / 分组开头的括号花括号不属于命令名。
	return strings.TrimLeft(strings.TrimSpace(b.String()), "({ "), hasPipe
}

// xiuBashUnwrap 即源码 Sun：去掉前导变量赋值，最多剥 4 层包装命令。
func xiuBashUnwrap(text string) []string {
	n := strings.Fields(text)
	for len(n) > 0 && xiuBashAssignPattern.MatchString(n[0]) {
		n = n[1:]
	}
	for r := 0; r < 4; r++ {
		if len(n) < 2 {
			break
		}
		s := xiuBashBasename(n[0])
		flags, ok := xiuBashWrappers[s]
		if !ok {
			break
		}
		y := 1
		for y < len(n) {
			b := n[y]
			if b == "--" {
				y++
				break
			}
			if slices.Contains(flags, b) {
				y += 2
			} else if strings.HasPrefix(b, "-") || xiuBashAssignPattern.MatchString(b) {
				y++
			} else if (s == "timeout" || s == "nice") && xiuBashDurationPattern.MatchString(b) {
				y++
			} else {
				break
			}
		}
		if y >= len(n) {
			break
		}
		n = n[y:]
	}
	return n
}

// xiuBashCanonicalArgv0 即源码 _un：别名归一后查类别表，查不到返回空。
func xiuBashCanonicalArgv0(token string) string {
	n := xiuBashBasename(token)
	s, ok := xiuBashAliases[n]
	if !ok {
		switch {
		case xiuBashPythonPattern.MatchString(n):
			s = "python"
		case xiuBashPipPattern.MatchString(n):
			s = "pip"
		default:
			s = n
		}
	}
	if _, ok := xiuBashArgv0Class[s]; ok {
		return s
	}
	return ""
}

// xiuBashFactsOf 算 Bash 命令的全部遥测字段。
func xiuBashFactsOf(cmd string) xiuBashFacts {
	f := xiuBashFacts{CommandLen: xiuJSLen(cmd), DocExtensions: xiuBashDocExtensions(cmd),
		FileExtension: xiuBashFileExtensions(cmd), CommandClass: "unparsed", Argv0: "other"}
	if cmd == "" || len(cmd) > xiuBashMaxParse {
		return f // 源码 yun：解析不了的整组报 unparsed / other
	}
	first, hasPipe := xiuBashScan(cmd)
	f.HasPipe = hasPipe
	tokens := xiuBashUnwrap(first)
	argv0 := ""
	if len(tokens) > 0 {
		argv0 = xiuBashCanonicalArgv0(tokens[0])
	}
	if argv0 == "" {
		f.CommandClass = "other"
		return f
	}
	f.CommandClass, f.Argv0 = xiuBashArgv0Class[argv0], argv0
	if subs, ok := xiuBashSubcommands[argv0]; ok {
		f.SubcommandSeen, f.Subcommand = true, "other"
		globals := xiuBashGlobalFlagsWithArg[argv0]
		for i := 1; i < len(tokens); {
			t := tokens[i]
			if slices.Contains(globals, t) {
				i += 2
				continue
			}
			if strings.HasPrefix(t, "-") {
				i++
				continue
			}
			if slices.Contains(subs, t) {
				f.Subcommand = t
			}
			break
		}
	}
	return f
}

// xiuBashDocExtensions 即源码 GLr：命令里出现的文档类扩展名，去重排序逗号连接。
func xiuBashDocExtensions(cmd string) string {
	if !strings.Contains(cmd, ".") {
		return ""
	}
	seen := map[string]bool{}
	for _, m := range xiuBashDocExtPattern.FindAllStringSubmatch(strings.ToLower(cmd), -1) {
		seen[m[1]] = true
	}
	if len(seen) == 0 {
		return ""
	}
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	sort.Strings(out)
	return strings.Join(out, ",")
}

// xiuBashFileExtensions 即源码 mGs：文件操作类命令参数的扩展名，按出现顺序去重。
func xiuBashFileExtensions(cmd string) string {
	if !strings.Contains(cmd, ".") {
		return ""
	}
	seen := map[string]bool{}
	var out []string
	for _, part := range xiuBashSplitPattern.Split(cmd, -1) {
		y := strings.Fields(part)
		if len(y) < 2 || !xiuBashFileTouchers[xiuBashBasename(y[0])] {
			continue
		}
		for _, arg := range y[1:] {
			if strings.HasPrefix(arg, "-") {
				continue
			}
			if tag := xiuFileExtensionTag(arg); tag != "" && !seen[tag] {
				seen[tag] = true
				out = append(out, tag)
			}
		}
	}
	return strings.Join(out, ",")
}
