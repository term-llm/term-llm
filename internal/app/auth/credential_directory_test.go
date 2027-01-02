package auth

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/cli"
	"github.com/term-llm/term-llm/internal/credentials"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestAuthCredentialDirectory(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("TERM_LLM_CREDENTIALS_DIR", "")
	must.NoErr(t, credentials.SaveChatGPTCredentials(&credentials.ChatGPTCredentials{AccessToken: "default-fixture"}))
	defaultPath, err := credentials.ChatGPTCredentialsPath()
	must.NoErr(t, err)
	custom := filepath.Join(t.TempDir(), "oauth")
	configPath := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "term-llm", "config.yaml")
	must.NoErr(t, os.WriteFile(configPath, []byte(fmt.Sprintf("credentials_dir: %q\n", custom)), 0o600))
	var output bytes.Buffer
	cmd := &cli.Command{}
	cmd.SetOut(&output)
	cmd.SetErr(&output)
	must.NoErr(t, RunStatus(cmd, nil))
	if strings.Contains(output.String(), "signed in;") {
		t.Fatalf("status fell back to default credentials: %s", output.String())
	}
	must.NoErr(t, credentials.SaveChatGPTCredentials(&credentials.ChatGPTCredentials{
		AccessToken: "custom-fixture", AccountID: "custom-account", ExpiresAt: time.Now().Add(time.Hour).Unix(),
	}))
	output.Reset()
	must.NoErr(t, RunStatus(cmd, nil))
	if !strings.Contains(output.String(), "custom-account") || !strings.Contains(output.String(), "signed in;") {
		t.Fatalf("status missed custom credentials: %s", output.String())
	}
	must.NoErr(t, RunLogout(cmd, []string{"chatgpt"}))
	if credentials.ChatGPTCredentialsExist() {
		t.Fatal("logout left custom credentials")
	}
	must.NoErr(t, must.ErrOf(os.Stat(defaultPath)), "logout changed default credentials")
}
