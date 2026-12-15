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
	for _, testCase := range []struct {
		name, token, authorization string
		want                       bool
	}{
		{"no token accepts anything", "", "", true},
		{"matching token", "secret", "Bearer secret", true},
		{"scheme in another case", "secret", "bearer secret", true},
		{"extra spaces before the token", "secret", "Bearer   secret", true},
		{"missing header", "secret", "", false},
		{"wrong token", "secret", "Bearer other", false},
		{"token with extra bytes", "secret", "Bearer secrets", false},
		{"empty bearer value", "secret", "Bearer   ", false},
		{"other scheme", "secret", "Basic secret", false},
		{"no scheme", "secret", "secret", false},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, "/", nil)
			request.Header.Set("Authorization", testCase.authorization)
			if got := IsAuthorized(request, testCase.token); got != testCase.want {
				t.Fatalf("IsAuthorized = %v, want %v", got, testCase.want)
			}
		})
	}
}

func TestTakeFromEnvTrimsAndHidesTheTokenFromChildren(t *testing.T) {
	const token = "daemon-token-under-test"
	t.Setenv(EnvName, "  "+token+" \n")
	if got := TakeFromEnv(); got != token {
		t.Fatalf("TakeFromEnv = %q, want the trimmed token", got)
	}
	// A child that inherits the environment, as one started without Env does.
	output, err := exec.Command("env").Output()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(output), token) || strings.Contains(string(output), EnvName) {
		t.Fatalf("a child process sees the token:\n%s", output)
	}
	if _, set := os.LookupEnv(EnvName); set {
		t.Fatal("variable is still set")
	}
}

func TestTakeFromEnvTreatsABlankValueAsNoToken(t *testing.T) {
	for _, value := range []string{"", " \t\n"} {
		t.Setenv(EnvName, value)
		if got := TakeFromEnv(); got != "" {
			t.Errorf("TakeFromEnv with %q = %q, want empty", value, got)
		}
	}
}
