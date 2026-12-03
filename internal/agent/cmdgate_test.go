package agent

import (
	"context"
	"testing"
)

func TestReadOnlyCommand(t *testing.T) {
	ro := []string{
		"ls -la", "cat main.go | head -20", "grep -rn foo . 2>/dev/null", "git status && git diff --stat",
		"go test ./... 2>&1 | tail -30", "go vet ./...", "gofmt -l .", "cd sub && ls", "FOO=1 go test ./x",
		"find . -name '*.go' | wc -l", "sed -n 1,20p file.go", "go build ./...", "git log --oneline -5",
	}
	for _, c := range ro {
		if !ReadOnlyCommand(c) {
			t.Errorf("should be read-only: %q", c)
		}
	}
	writes := []string{
		"printf '// end\\n' >> main.go", "echo x > f", "gofmt -w main.go", "sed -i 's/a/b/' f", "rm -rf build",
		"find . -name '*.tmp' -delete", "git commit -am x", "go build", "go test -c -o t.test", "tee out.txt",
		"cat a | tee b", "python3 script.py", "make", "npm install", "sort -o out in", "echo $(rm x)",
		"git checkout -- .", "go mod tidy", "env rm x", "mv a b", "curl -o x http://h", "",
	}
	for _, c := range writes {
		if ReadOnlyCommand(c) {
			t.Errorf("must ask: %q", c)
		}
	}
}

func TestGateCommandsAsksOnlyForWrites(t *testing.T) {
	reg := NewRegistry()
	ran := 0
	reg.Register(Tool{Def: schema("bash", "", obj(props{"command": str("")}, "command")),
		Handler: func(context.Context, map[string]any) (string, error) { ran++; return "ok", nil }})
	var asked []string
	answer := false
	GateCommands(reg, func(cmd string) bool { asked = append(asked, cmd); return answer })
	bash, _ := reg.Get("bash")
	if out, _ := bash.Handler(context.Background(), map[string]any{"command": "git status"}); out != "ok" || len(asked) != 0 {
		t.Fatalf("read-only must run unasked: %q asked=%v", out, asked)
	}
	if out, _ := bash.Handler(context.Background(), map[string]any{"command": "echo x >> f"}); out != commandRejectMsg || ran != 1 {
		t.Fatalf("a rejected write must not run: %q ran=%d", out, ran)
	}
	answer = true
	if out, _ := bash.Handler(context.Background(), map[string]any{"command": "rm f"}); out != "ok" || ran != 2 || len(asked) != 2 {
		t.Fatalf("an approved write runs: %q ran=%d asked=%v", out, ran, asked)
	}
}
