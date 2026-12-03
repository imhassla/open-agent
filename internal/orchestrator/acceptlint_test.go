package orchestrator

import (
	"os/exec"
	"strings"
	"testing"
)

func TestRepairAcceptanceSpacing(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "build and test glued",
			in:   "go build./... && go test./bench",
			want: "go build ./... && go test ./bench",
		},
		{
			name: "test -d glued",
			in:   "test -d./bench",
			want: "test -d ./bench",
		},
		{
			name: "overlapping matches all fixed",
			in:   "test -d./a && test -f./b",
			want: "test -d ./a && test -f ./b",
		},
		{
			name: "already correct build and test",
			in:   "go build ./... && go test ./...",
			want: "go build ./... && go test ./...",
		},
		{
			name: "path segment untouched",
			in:   "cat a/./b",
			want: "cat a/./b",
		},
		{
			name: "url untouched",
			in:   "curl http://h/./p",
			want: "curl http://h/./p",
		},
		{
			name: "unknown word untouched",
			in:   "echo 'x./y'",
			want: "echo 'x./y'",
		},
		{
			name: "cd sub then test untouched",
			in:   "cd sub && go test ./...",
			want: "cd sub && go test ./...",
		},
		{
			name: "multi-line untouched",
			in:   "go build ./...\ngo test ./...",
			want: "go build ./...\ngo test ./...",
		},
		{
			name: "pipeline untouched",
			in:   "grep -q 'foo' file | wc -l",
			want: "grep -q 'foo' file | wc -l",
		},
		{
			name: "idempotent on repaired output",
			in:   "go build ./... && go test ./bench",
			want: "go build ./... && go test ./bench",
		},
		{
			name: "after semicolon and pipe",
			in:   "true; ls./x | cat./y",
			want: "true; ls ./x | cat ./y",
		},
		{
			name: "after open paren",
			in:   "(mkdir./out)",
			want: "(mkdir ./out)",
		},
		{
			name: "empty stays empty",
			in:   "",
			want: "",
		},
		{
			name: "find glued",
			in:   "find./src -name x",
			want: "find ./src -name x",
		},
		{
			name: "cat glued",
			in:   "cat./a",
			want: "cat ./a",
		},
		{
			name: "diff glued",
			in:   "diff./a ./b",
			want: "diff ./a ./b",
		},
		{
			name: "wc glued",
			in:   "wc./f",
			want: "wc ./f",
		},
		{
			name: "node glued",
			in:   "node./x.js",
			want: "node ./x.js",
		},
		{
			name: "python3 glued",
			in:   "python3./t.py",
			want: "python3 ./t.py",
		},
		{
			name: "pytest glued",
			in:   "pytest./tests",
			want: "pytest ./tests",
		},
		{
			name: "grep word not glued to path untouched",
			in:   "grep x./f",
			want: "grep x./f",
		},
		{
			name: "quoted node untouched",
			in:   "echo 'node./x'",
			want: "echo 'node./x'",
		},
		{
			name: "node path segment untouched",
			in:   "a/node./b",
			want: "a/node./b",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := repairAcceptanceSpacing(tc.in)
			if got != tc.want {
				t.Fatalf("repairAcceptanceSpacing(%q) = %q, want %q", tc.in, got, tc.want)
			}
			// Repair must be idempotent.
			if again := repairAcceptanceSpacing(got); again != got {
				t.Fatalf("repairAcceptanceSpacing not idempotent: %q -> %q", got, again)
			}
		})
	}
}

func TestLintAcceptance(t *testing.T) {
	bashAvailable := true
	if _, err := exec.LookPath("bash"); err != nil {
		bashAvailable = false
	}

	failCases := []struct {
		name    string
		in      string
		wantSub string
		shell   bool // requires bash to be present
	}{
		{
			name:    "trailing or true after chain",
			in:      "go build ./... && go test ./... && false || true",
			wantSub: "acceptance always passes",
		},
		{
			name:    "trailing or true",
			in:      "go test ./... || true",
			wantSub: "acceptance always passes",
		},
		{
			name:    "trailing or colon",
			in:      "go test ./... || :",
			wantSub: "acceptance always passes",
		},
		{
			name:    "trailing or true with semicolon",
			in:      "go test ./... || true;",
			wantSub: "acceptance always passes",
		},
		{
			name:    "trailing or exit zero",
			in:      "go test ./... || exit 0",
			wantSub: "acceptance always passes",
		},
		{
			name:    "trailing or true with trailing comment",
			in:      "go test ./... || true # ignore",
			wantSub: "acceptance always passes",
		},
		{
			name:    "trailing or true glued",
			in:      "go test ./...||true",
			wantSub: "acceptance always passes",
		},
		{
			name:    "trailing semicolon true",
			in:      "make check; true",
			wantSub: "acceptance always passes",
		},
		{
			name:    "trailing or bin true",
			in:      "make check || /bin/true",
			wantSub: "acceptance always passes",
		},
		{
			name:    "subshell or exit zero",
			in:      "(make check) || exit 0",
			wantSub: "acceptance always passes",
		},
		{
			name:    "background then true",
			in:      "make check & true",
			wantSub: "acceptance always passes",
		},
		{
			name:    "pipeline to true",
			in:      "make check | true",
			wantSub: "acceptance always passes",
		},
		{
			name:    "trailing or true padded",
			in:      "go test ./... ||  true  ",
			wantSub: "acceptance always passes",
		},
		{
			name:    "inverted status test",
			in:      "! ./todo add x; test $? -eq 2",
			wantSub: "acceptance inverts a command's status",
		},
		{
			name:    "inverted bracket status test",
			in:      "! ./todo add x; [ $? -eq 2 ]",
			wantSub: "acceptance inverts a command's status",
		},
		{
			name:    "invalid shell trailing and",
			in:      "go build ./... &&",
			wantSub: "acceptance is not valid shell",
			shell:   true,
		},
		{
			name:    "invalid shell unclosed if",
			in:      "if true; then echo",
			wantSub: "acceptance is not valid shell",
			shell:   true,
		},
	}

	for _, tc := range failCases {
		t.Run("fail/"+tc.name, func(t *testing.T) {
			if tc.shell && !bashAvailable {
				t.Skip("bash not available in PATH")
			}
			err := lintAcceptance(tc.in)
			if err == nil {
				t.Fatalf("lintAcceptance(%q) = nil, want error containing %q", tc.in, tc.wantSub)
			}
			if !strings.HasPrefix(err.Error(), "acceptance ") {
				t.Fatalf("lintAcceptance(%q) error %q does not start with %q", tc.in, err.Error(), "acceptance ")
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("lintAcceptance(%q) error = %q, want substring %q", tc.in, err.Error(), tc.wantSub)
			}
		})
	}

	passCases := []struct {
		name string
		in   string
	}{
		{name: "empty", in: ""},
		{name: "whitespace only", in: "   \n\t "},
		{name: "build and test", in: "go build ./... && go test ./..."},
		{name: "cd then test", in: "cd x && go test ./..."},
		{name: "redirect and grep", in: "go test ./... 2>&1 | grep -q PASS"},
		{name: "test -s and grep", in: "test -s out.txt && grep -q 'hello world' out.txt"},
		{name: "or with explicit failure", in: "go test ./... || (echo failed; exit 1)"},
		{name: "set -e multi-line", in: "set -e\ngo build ./...\ngo test ./..."},
		{name: "negated grep alone", in: "! grep -q TODO main.go"},
		{name: "command substitution", in: "test \"$(go list ./... | wc -l)\" -gt 0"},
		{name: "or block with failure", in: "grep -q x || { echo missing; exit 1; }"},
		{name: "or of two tests", in: "test -f a || test -f b"},
		{name: "double quoted or true", in: "echo \"|| true\""},
		{name: "single quoted or true", in: "echo '|| true'"},
		{name: "and echo true", in: "go test ./... && echo true"},
		{name: "grep for true", in: "grep -q true file"},
		{name: "commented out or true", in: "test -f x # || true"},
		{name: "cat truefile", in: "cat truefile"},
		{name: "bracket or exit one", in: "[ -f a ] || exit 1"},
		{name: "and true", in: "go test ./... && true"},
		{name: "and colon", in: "make check && :"},
		{name: "redirect all then and true", in: "go vet ./... &>/dev/null && true"},
	}

	for _, tc := range passCases {
		t.Run("pass/"+tc.name, func(t *testing.T) {
			if err := lintAcceptance(tc.in); err != nil {
				t.Fatalf("lintAcceptance(%q) = %v, want nil", tc.in, err)
			}
		})
	}
}

// TestLintAcceptanceCheckOrder verifies that the vacuous and inverted checks run
// before the shell-syntax check, so a command that is both vacuous and invalid
// shell reports the vacuous error.
func TestLintAcceptanceCheckOrder(t *testing.T) {
	err := lintAcceptance("go build ./... && || true")
	if err == nil {
		t.Fatal("expected an error")
	}
	if !strings.Contains(err.Error(), "acceptance always passes") {
		t.Fatalf("expected vacuous error first, got %q", err.Error())
	}

	err = lintAcceptance("! ./todo add x; test $? -eq 2 &&")
	if err == nil {
		t.Fatal("expected an error")
	}
	if !strings.Contains(err.Error(), "acceptance inverts a command's status") {
		t.Fatalf("expected inverted error before shell check, got %q", err.Error())
	}
}

func TestLintRejectsTriviallyTrueTail(t *testing.T) {
	bad := []string{
		"grep -rq -- '--json' . >/dev/null 2>&1; test -d . && ls >/dev/null",
		"echo ok",
		"python3 t.py; pwd",
		"printf '%s\\n' noted | grep -qx noted",
	}
	for _, a := range bad {
		if err := lintAcceptance(a); err == nil {
			t.Errorf("vacuous acceptance passed lint: %q", a)
		}
	}
	good := []string{
		"grep -q 'func SumTo' sum.go && echo 'SumTo function found'",
		"go build ./... && go test ./... && echo done",
		"ls out/report.pdf",
		"python3 -m unittest discover -v",
		"echo \"$(python3 wc.py -l a.txt)\" | grep -q 2",
	}
	for _, a := range good {
		if err := lintAcceptance(a); err != nil {
			t.Errorf("real acceptance rejected: %q: %v", a, err)
		}
	}
}
