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
