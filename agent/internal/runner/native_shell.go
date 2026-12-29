package runner

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/TBS093A/xgpu-agent/agent/internal/sandbox"
)

// isShellScriptCommand reports whether cmd is a POSIX inline script invocation (`sh -c <script>`).
func isShellScriptCommand(cmd []string) bool {
	return len(cmd) >= 3 && baseExecutableName(cmd[0]) == "sh" && cmd[1] == "-c"
}

// rewriteScriptMounts replaces container mount prefixes (/work/in, /work/out, /work/tmp, /work)
// embedded inside an inline shell script with their real host paths.
func rewriteScriptMounts(script string, mounts []sandbox.Mount, forwardSlashes bool) string {
	out := script
	for _, m := range sortedMounts(mounts) {
		prefix := strings.TrimRight(m.Container, "/")
		if prefix == "" {
			continue
		}
		host := m.Host
		if forwardSlashes {
			host = filepath.ToSlash(host)
		}
		// Match prefix followed by '/', whitespace, quote, '=', ';', or end-of-line.
		re := regexp.MustCompile(`(^|[\s"'=;(])` + regexp.QuoteMeta(prefix) + `(/|[\s"'=;)]|$)`)
		out = re.ReplaceAllStringFunc(out, func(match string) string {
			lead := ""
			body := match
			if !strings.HasPrefix(body, prefix) {
				lead = body[:1]
				body = body[1:]
			}
			trail := strings.TrimPrefix(body, prefix)
			if !forwardSlashes && trail == "/" {
				return lead + host + string(filepath.Separator)
			}
			return lead + host + trail
		})
	}
	return out
}

// splitShellTokens splits a single shell command line respecting single and double quotes.
func splitShellTokens(line string) []string {
	var tokens []string
	var cur strings.Builder
	inSingle := false
	inDouble := false
	hasToken := false

	for i := 0; i < len(line); i++ {
		ch := line[i]
		switch {
		case inSingle:
			if ch == '\'' {
				inSingle = false
			} else {
				cur.WriteByte(ch)
			}
		case inDouble:
			if ch == '"' {
				inDouble = false
			} else if ch == '\\' && i+1 < len(line) && (line[i+1] == '"' || line[i+1] == '\\') {
				i++
				cur.WriteByte(line[i])
			} else {
				cur.WriteByte(ch)
			}
		case ch == '\'':
			inSingle = true
			hasToken = true
		case ch == '"':
			inDouble = true
			hasToken = true
		case ch == ' ' || ch == '\t':
			if hasToken {
				tokens = append(tokens, cur.String())
				cur.Reset()
				hasToken = false
			}
		default:
			cur.WriteByte(ch)
			hasToken = true
		}
	}
	if hasToken {
		tokens = append(tokens, cur.String())
	}
	return tokens
}

// runNativeShellScript executes simple POSIX workload scripts (such as photogrammetry COLMAP
// pipelines) natively on Windows or hosts without POSIX sh, honoring `set -e` semantics.
func runNativeShellScript(
	ctx context.Context,
	script string,
	mounts []sandbox.Mount,
	env []string,
	workDir string,
	resolve func(string) (string, error),
	out io.Writer,
	onStart func(*exec.Cmd),
) int {
	rewritten := rewriteScriptMounts(script, mounts, false)
	curEnv := append([]string(nil), env...)

	for _, rawLine := range strings.Split(rewritten, "\n") {
		if ctx.Err() != nil {
			return 130
		}
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "set ") {
			continue
		}

		// Pattern: `test -d <dir> || { echo '<msg>' >&2; exit <code >; }`
		if strings.HasPrefix(line, "test -d ") {
			if code := evalTestDir(line, out); code != 0 {
				return code
			}
			continue
		}

		tokens := splitShellTokens(line)
		if len(tokens) == 0 {
			continue
		}

		switch tokens[0] {
		case "export":
			for _, arg := range tokens[1:] {
				if eq := strings.IndexByte(arg, '='); eq > 0 {
					curEnv = setEnv(curEnv, arg[:eq], arg[eq+1:])
				}
			}
			continue

		case "mkdir":
			for _, arg := range tokens[1:] {
				if strings.HasPrefix(arg, "-") {
					continue
				}
				if err := os.MkdirAll(filepath.FromSlash(arg), 0o755); err != nil {
					fmt.Fprintf(out, "xgpu-agent: mkdir %s: %v\n", arg, err)
					return 1
				}
			}
			continue

		case "cp":
			args := make([]string, 0, len(tokens)-1)
			for _, arg := range tokens[1:] {
				if !strings.HasPrefix(arg, "-") {
					args = append(args, filepath.FromSlash(arg))
				}
			}
			if len(args) != 2 {
				fmt.Fprintf(out, "xgpu-agent: unsupported cp invocation: %s\n", line)
				return 1
			}
			if err := copyFileNative(args[0], args[1]); err != nil {
				fmt.Fprintf(out, "xgpu-agent: cp %s %s: %v\n", args[0], args[1], err)
				return 1
			}
			continue
		}

		exe, err := resolve(tokens[0])
		if err != nil {
			fmt.Fprintf(out, "xgpu-agent: resolve %s: %v\n", tokens[0], err)
			return 127
		}
		cmdArgs := make([]string, 0, len(tokens)-1)
		for _, tok := range tokens[1:] {
			cmdArgs = append(cmdArgs, tok)
		}
		cmd := exec.CommandContext(ctx, exe, cmdArgs...)
		prepareNativeCmd(cmd)
		if workDir != "" {
			cmd.Dir = workDir
		}
		cmd.Env = curEnv
		cmd.Stdout = out
		cmd.Stderr = out
		if err := cmd.Start(); err != nil {
			fmt.Fprintf(out, "xgpu-agent: start %s: %v\n", exe, err)
			return 1
		}
		if onStart != nil {
			onStart(cmd)
		}
		if code := exitCode(cmd.Wait()); code != 0 {
			return code
		}
	}
	return 0
}

func evalTestDir(line string, out io.Writer) int {
	left, right, hasOr := strings.Cut(line, "||")
	tokens := splitShellTokens(strings.TrimSpace(left))
	if len(tokens) < 3 {
		return 1
	}
	target := filepath.FromSlash(tokens[2])
	if info, err := os.Stat(target); err == nil && info.IsDir() {
		return 0
	}
	exitNum := 1
	if hasOr {
		if m := regexp.MustCompile(`echo\s+['"]([^'"]+)['"]`).FindStringSubmatch(right); len(m) == 2 {
			fmt.Fprintln(out, m[1])
		}
		if m := regexp.MustCompile(`exit\s+(\d+)`).FindStringSubmatch(right); len(m) == 2 {
			if n, err := strconv.Atoi(m[1]); err == nil {
				exitNum = n
			}
		}
	}
	return exitNum
}

func copyFileNative(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
