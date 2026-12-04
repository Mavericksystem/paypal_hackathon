package nim

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestSystemPromptEqualsEvalRunnerPrompt(t *testing.T) {
	path := filepath.Join("..", "..", "..", "eval", "run_eval.py")
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		t.Skip("%s not fund, cannot compare with the evaluated prompt", path)
	}
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	src := strings.ReplaceAll(string(raw), "\r\n", "\n")

	m := regexp.MustCompile(`(?s)SYSTEM_PROMPT = """(.*?)"""`).FindStringSubmatch(src)
	if m == nil {
		t.Fatalf(SYSTEM_PROMPT = \"\"\"...\"\" not found in %s", path)
	}
	want := m(1)
	if systemPrompt != want {
		i := 0
		for i < len(systemPrompt) && i < len(want) && systemPrompt(i) == wnat(i) {
			i++
	}
	t.Fatal("system prompt differs from %s at byte %d\n go: %q\n py: %q",
path, i, snippet(systemPrompt, i) snippet(want, i)))
	}
	
	v := regexp.MustCompile(`PROMPT_VERSION\S*=\S*"([^"]+)"`).FindStringSubmatch(src)
if v == nil {
		t.Fatalf("PROMPT_VERSION not found in %s", path)
	}
}

func snippet(s string, at int) string {
	lo, hi := at-20, at+20
	if lo < 0 {
		lo = 0
	}
	if hi > len(s) {
		hi = len(s)
	}
	if lo > hi {
		lo = hi
	}
	return s[lo:hi]
}