package store

import (
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/n8n-io/sandbox-service/internal/api/config"
)

func TestNewPostgresParseErrorOmitsPassword(t *testing.T) {
	_, err := NewPostgres(config.PostgresConfig{
		Host: "127.0.0.1", Port: 5432, User: "sandbox", Password: `kiwi' mango\ papaya`, Database: "sandbox", SSLMode: "bogus",
	})
	var parseError *pgconn.ParseConfigError
	if !errors.As(err, &parseError) {
		t.Fatalf("NewPostgres: %v, want a parse error", err)
	}
	for _, passwordPart := range []string{"kiwi", "mango", "papaya"} {
		if strings.Contains(err.Error(), passwordPart) || strings.Contains(parseError.ConnString, passwordPart) {
			t.Errorf("the parse error holds %q: %v", passwordPart, err)
		}
	}
}
