package service

import (
	"strings"
	"testing"
)

// 期望值逐条按源码 FQ/Sun/_un/Hur/mGs/GLr 手算。
func TestXiuBashFactsOf(t *testing.T) {
	cases := []struct {
		name, cmd         string
		class, argv0, sub string // sub 为空 = 不该带 bash_subcommand
		pipe              bool
		fileExt, docExt   string
	}{
		{name: "引号里的管道不算", cmd: `git -C /repo commit -m "fix: a | b"`,
			class: "vcs", argv0: "git", sub: "commit"},
		{name: "管道 + 扩展名", cmd: `cat a.TXT | grep foo > out.json`,
			class: "file_read", argv0: "cat", pipe: true, fileExt: "txt,json", docExt: "json,txt"},
		{name: "赋值前缀 + 包装命令 + 别名", cmd: `FOO=1 sudo -u root timeout 30s python3 -m pytest`,
			class: "lang_runtime", argv0: "python"},
		{name: "子 shell 取第一条命令", cmd: `(cd sub && npm --prefix x run build)`,
			class: "shell_builtin", argv0: "cd"},
		{name: "2>&1 里的 & 不是分隔符", cmd: `ls 2>&1 | head`,
			class: "file_search", argv0: "ls", pipe: true},
		{name: "分号在引号内", cmd: `echo "a;b" ; ls`,
			class: "shell_builtin", argv0: "echo"},
		{name: "未登记命令", cmd: `./run.sh --fast`, class: "other", argv0: "other"},
		{name: "子命令命中", cmd: `docker compose up -d`, class: "container_infra", argv0: "docker", sub: "compose"},
		{name: "gh 子命令", cmd: `gh pr view 12`, class: "github_cli", argv0: "gh", sub: "pr"},
		{name: "子命令不在表里", cmd: `npm frobnicate`, class: "package_manager", argv0: "npm", sub: "other"},
		{name: "只有选项没有子命令", cmd: `git --version`, class: "vcs", argv0: "git", sub: "other"},
		{name: "pip3 别名", cmd: `pip3 install requests`, class: "package_manager", argv0: "pip", sub: "install"},
		{name: "pythonX.Y 正则", cmd: `python3.11 main.py`, class: "lang_runtime", argv0: "python"},
		{name: "|| 不是管道", cmd: `make || true`, class: "build_test", argv0: "make"},
		{name: "env 包装", cmd: `env -u HOME node app.js`, class: "lang_runtime", argv0: "node"},
		{name: "包装命令后面没东西", cmd: `sudo`, class: "process_system", argv0: "sudo"},
		// 边界：heredoc 正文里的 | 被我们当成管道（真 CC 用 tree-sitter 不会）；第一条命令仍正确。
		{name: "heredoc 边界", cmd: "cat <<EOF\na | b\nEOF", class: "file_read", argv0: "cat", pipe: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := xiuBashFactsOf(tc.cmd)
			if f.CommandClass != tc.class || f.Argv0 != tc.argv0 {
				t.Errorf("class/argv0 = %s/%s，期望 %s/%s", f.CommandClass, f.Argv0, tc.class, tc.argv0)
			}
			if (tc.sub != "") != f.SubcommandSeen || f.Subcommand != tc.sub {
				t.Errorf("subcommand = %q(seen=%v)，期望 %q", f.Subcommand, f.SubcommandSeen, tc.sub)
			}
			if f.HasPipe != tc.pipe {
				t.Errorf("has_pipe = %v，期望 %v", f.HasPipe, tc.pipe)
			}
			if f.FileExtension != tc.fileExt || f.DocExtensions != tc.docExt {
				t.Errorf("ext = %q / %q，期望 %q / %q", f.FileExtension, f.DocExtensions, tc.fileExt, tc.docExt)
			}
			if f.CommandLen != xiuJSLen(tc.cmd) {
				t.Errorf("bashCommandLen = %d", f.CommandLen)
			}
		})
	}
}

// 源码 yun：空命令与超长命令不解析，整组报 unparsed / other / 无管道。
func TestXiuBashUnparsed(t *testing.T) {
	for _, cmd := range []string{"", strings.Repeat("a | ", 2501)} {
		f := xiuBashFactsOf(cmd)
		if f.CommandClass != "unparsed" || f.Argv0 != "other" || f.HasPipe || f.SubcommandSeen {
			t.Errorf("len=%d 应整组 unparsed：%+v", len(cmd), f)
		}
	}
}

// bashCommandLen 是 JS 字符串长度（UTF-16 码元），不是字节数。
func TestXiuBashCommandLenUTF16(t *testing.T) {
	if got := xiuBashFactsOf("echo 你好😀").CommandLen; got != 9 {
		t.Errorf("echo 你好😀 的 JS 长度应为 9，实际 %d", got)
	}
}

// hz()：Node extname 语义 + 小写去点 + 超过 10 字符记 other。
func TestXiuBashFileExtensionTag(t *testing.T) {
	cases := map[string]string{
		"a/b.MD":                "md",
		".bashrc":               "", // 点开头且只有一个点：Node 认为没有扩展名
		"dir.d/file":            "",
		"file.":                 "",
		"x.verylongextension":   "other",
		"/abs/path/archive.tgz": "tgz",
		"dir/":                  "",
	}
	for in, want := range cases {
		if got := xiuFileExtensionTag(in); got != want {
			t.Errorf("hz(%q) = %q，期望 %q", in, got, want)
		}
	}
}

// mGs 只看文件操作类命令；GLr 只认文档类扩展名，且没有点就直接返回。
func TestXiuBashExtensionHelpers(t *testing.T) {
	if got := xiuBashFileExtensions("npm run build.js"); got != "" {
		t.Errorf("npm 不在 BG 表里，不应取扩展名：%q", got)
	}
	if got := xiuBashFileExtensions("rm -f a.go b.go c.py"); got != "go,py" {
		t.Errorf("应按出现顺序去重：%q", got)
	}
	if got := xiuBashFileExtensions("rm"); got != "" {
		t.Errorf("无点直接返回：%q", got)
	}
	if got := xiuBashDocExtensions("pandoc x.DOCX -o y.pdf && cat z.md"); got != "docx,md,pdf" {
		t.Errorf("GLr 应排序去重：%q", got)
	}
	if got := xiuBashDocExtensions("go build ./..."); got != "" {
		t.Errorf("没有文档扩展名应为空：%q", got)
	}
}
