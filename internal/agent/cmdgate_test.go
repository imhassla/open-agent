package agent

import (
	"context"
	"testing"
)

func TestReadOnlyCommand(t *testing.T) {
	ro := []string{
		"ls -la", "cat main.go | head -20", "grep -rn foo . 2>/dev/null", "git status && git diff --stat",
		"go test ./... 2>&1 | tail -30", "go vet ./...", "gofmt -l .", "cd sub && ls", "LC_ALL=C sort f",
		"find . -name '*.go' | wc -l", "sed -n 1,20p file.go", "sed -n '1,20p' f", "go build ./...",
		"git log --oneline -5", "go test -v -count=1 ./...", "go test -cover -run TestX ./pkg",
		"grep -n 'a|b' f", "grep -E 'x&y' f", "echo 'a > b'", "grep 'foo$' f", "grep -n '(x)' f",
		"git branch -vv", "git remote -v", "git stash list", "uniq -f 1 in", "sed 's/a/b/g' f",
		"ls >/dev/null 2>&1", "cat < f", "go list -m all", "find . -type f -newer x -print",
	}
	for _, c := range ro {
		if !ReadOnlyCommand(c) {
			t.Errorf("should be read-only: %q", c)
		}
	}
	writes := []string{
		// earlier cases
		"printf '// end\n' >> main.go", "echo x > f", "gofmt -w main.go", "sed -i 's/a/b/' f", "rm -rf build",
		"find . -name '*.tmp' -delete", "git commit -am x", "go build", "go test -c -o t.test", "tee out.txt",
		"cat a | tee b", "python3 script.py", "make", "npm install", "sort -o out in", "echo $(rm x)",
		"git checkout -- .", "go mod tidy", "env rm x", "mv a b", "curl -o x http://h", "",
		// review round: quoting / expansion
		"find . '-delete'", "find . -de''lete", "find . ${X:--delete}", `sed "-i" s/a/b/ f`,
		"printf -v X %s -delete; find . $X", "echo ${a:=$}", `echo "$HOME"`, "ls \\\n-la",
		// env prefixes, paths
		"GIT_EXTERNAL_DIFF=rm git diff", "GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=diff.external GIT_CONFIG_VALUE_0=rm git diff",
		"GOFLAGS=-toolexec=/tmp/x go vet ./...", "PATH=/tmp/evil ls", "LD_PRELOAD=x.so ls",
		"./scripts/ls", "/tmp/evil/cat x",
		// redirect tricks
		"ls >&2x", "printf 'package a' >&2.go", "echo hi >/dev/nullx", "ls &>out", "cat <<EOF", "cat <>f",
		// sed
		"sed -n 'w out' f", "sed -n 's/a/b/w out' f", "sed 'e cmd' f", "sed -Ei s/a/b/ f", "sed -ni p f",
		"sed --in-pl s/a/b/ f", "sed -f script f",
		// sort / tree / file / rg / date / hostname
		"sort -uo out in", "sort --outp=out in", "sort --compress-program=sh big", "tree -fo out", "tree -R -L1 -H .",
		"file -C -m x", "rg --pre sh .", "rg --pre=/tmp/x foo", "date -s 12:00", "date 0101", "hostname evil",
		// git
		"git grep -Orm module", "git grep --open-files-in-pager=rm x", "git diff --ext-diff", "git log --output=f",
		// go / cargo
		"go test -toolexec=/tmp/x ./...", "go test -exec=/tmp/x ./...", "go vet -vettool=/tmp/x ./...",
		"go list -toolexec=/tmp/x -export ./...", "go build -toolexec=/tmp/x ./...", "go test --c ./x",
		"go test --o=x ./x", "gofmt --w f.go", "go env --w GOPROXY=x", "go env -u GOFLAGS", "go test -mod=mod ./...",
		"go build -o /tmp/bin ./...", "cargo check --config build.rustc-wrapper=x", "cargo test -Zfoo",
		// grouping
		"(rm x)", "{ rm x; }", "ls;rm x", "ls |& rm x",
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
