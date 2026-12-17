package runner

import (
	"fmt"
	"strings"
)

const (
	maxLoggedArgBytes  = 200
	loggedArgPrefixLen = 120
)

// summarizeCommand formats an executable and its arguments for structured logs without dumping
// multi-kilobyte inline scripts (such as `python -c ...` or `blender --python-expr ...`) into
// agent logs or the Desktop UI log ring buffer.
func summarizeCommand(exe string, args []string) string {
	parts := make([]string, 0, len(args)+1)
	parts = append(parts, exe)
	for i, arg := range args {
		prev := ""
		if i > 0 {
			prev = args[i-1]
		}
		parts = append(parts, summarizeArg(prev, arg))
	}
	return strings.Join(parts, " ")
}

func summarizeArg(prevFlag, arg string) string {
	if len(arg) <= maxLoggedArgBytes && !isInlineCodeFlag(prevFlag) {
		return arg
	}
	singleLine := strings.ReplaceAll(strings.ReplaceAll(arg, "\r", " "), "\n", " ")
	if len(singleLine) <= maxLoggedArgBytes {
		return singleLine
	}
	return fmt.Sprintf("%s... (%d bytes)", singleLine[:loggedArgPrefixLen], len(arg))
}

func isInlineCodeFlag(flag string) bool {
	return flag == "-c" || flag == "--python-expr"
}
