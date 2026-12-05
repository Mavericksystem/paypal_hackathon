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
		t.Skipf("%s not found, cannot compare with the evaluated prompt", path)
	}
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	src := strings.ReplaceAll(string(raw), "\r\n", "\n")

	m := regexp.MustCompile(`(?s)SYSTEM_PROMPT = """(.*?)"""`).FindStringSubmatch(src)
	if m == nil {
		t.Fatalf("SYSTEM_PROMPT = \"\"\"...\"\"\" not found in %s", path)
	}
	want := m[1]
	if systemPrompt != want {
		i := 0
		for i < len(systemPrompt) && i < len(want) && systemPrompt[i] == want[i] {
			i++
		}
		t.Fatalf("system prompt differs from %s at byte %d\ngo: %q\npy: %q",
			path, i, snippet(systemPrompt, i), snippet(want, i))
	}

	v := regexp.MustCompile(`(?m)^PROMPT_VERSION\s*=\s*"([^"]+)"`).FindStringSubmatch(src)
	if v == nil {
		t.Fatalf("PROMPT_VERSION not found in %s", path)
	}
	if v[1] != PromptVersion {
		t.Fatalf("prompt version = %q, want %q", PromptVersion, v[1])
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
