package daemontoken

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestIsAuthorized(t *testing.T) {
	cases := []struct {
		name          string
		token         string
		authorization string
		want          bool
	}{
		{"no token accepts a request without a header", "", "", true},
		{"no token accepts any header", "", "Bearer anything", true},
		{"matching token", "secret", "Bearer secret", true},
		{"missing header", "secret", "", false},
		{"wrong token", "secret", "Bearer other", false},
		{"prefix of the token", "secret", "Bearer secre", false},
		{"token with extra bytes", "secret", "Bearer secrets", false},
		{"empty bearer value", "secret", "Bearer ", false},
		{"lower-case scheme", "secret", "bearer secret", true},
		{"upper-case scheme", "secret", "BEARER secret", true},
		{"extra spaces before the token", "secret", "Bearer   secret", true},
		{"scheme without a space", "secret", "Bearersecret", false},
		{"only spaces after the scheme", "secret", "Bearer   ", false},
		{"other scheme", "secret", "Basic secret", false},
		{"no scheme", "secret", "secret", false},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, "/", nil)
			if testCase.authorization != "" {
				request.Header.Set("Authorization", testCase.authorization)
			}
			if got := IsAuthorized(request, testCase.token); got != testCase.want {
				t.Fatalf("IsAuthorized = %v, want %v", got, testCase.want)
			}
		})
	}
}

func TestTakeFromEnvHidesTheTokenFromChildProcesses(t *testing.T) {
	const token = "daemon-token-under-test"
	t.Setenv(EnvName, token)
	if got := TakeFromEnv(); got != token {
		t.Fatalf("TakeFromEnv = %q, want the token", got)
	}
	// A command that inherits the daemon's environment, as a child process
	// started without an explicit Env does.
	output, err := exec.Command("env").Output()
	if err != nil {
		t.Fatalf("env: %v", err)
	}
	if strings.Contains(string(output), EnvName) || strings.Contains(string(output), token) {
		t.Fatalf("a child process sees the token:\n%s", output)
	}
	if _, set := os.LookupEnv(EnvName); set {
		t.Fatal("variable is still set")
	}
	if got := TakeFromEnv(); got != "" {
		t.Fatalf("second TakeFromEnv = %q, want empty", got)
	}
}

func TestTakeFromEnvTrimsAndTreatsBlankAsUnset(t *testing.T) {
	for _, testCase := range []struct{ name, value, want string }{
		{"spaces around the token", "  secret \n", "secret"},
		{"only whitespace", " \t\n ", ""},
		{"empty", "", ""},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Setenv(EnvName, testCase.value)
			if got := TakeFromEnv(); got != testCase.want {
				t.Fatalf("TakeFromEnv = %q, want %q", got, testCase.want)
			}
			if _, set := os.LookupEnv(EnvName); set {
				t.Fatal("variable is still set")
			}
		})
	}
}
