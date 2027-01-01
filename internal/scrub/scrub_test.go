package scrub

import (
	"strings"
	"testing"
	"time"
)

// Fake secrets are concatenated so that secret scanners do not flag this file.
var (
	alnum = "a1B2c3D4e5F6g7H8i9J0k1L2m3N4o5P6q7R8s9T0"
	b64   = strings.Repeat("QUJDREVGR0hJSktM", 4)
	pem   = "-----BEGIN RSA " + "PRIVATE KEY-----\n" + b64 + "\n" + b64 + "\nZm9v\n-----END RSA " + "PRIVATE KEY-----"
)

func TestSecrets(t *testing.T) {
	cases := []struct{ in, want string }{
		{"key:\n" + pem + "\ndone", "key:\n[redacted]\ndone"},
		{"cut -----BEGIN " + "PRIVATE KEY-----\n" + b64 + "\nend", "cut [redacted]\nend"},
		{"jwt eyJ" + "hbGciOi.eyJ" + "zdWIiOi.c2lnbmF0dXJl ok", "jwt [redacted] ok"},
		{"Authorization: Bearer " + alnum, "Authorization: Bearer [redacted]"},
		{"Authorization: Basic " + "dXNlcjpwYXNz", "Authorization: Basic [redacted]"},
		{`-H "authorization: token ` + "abcdefgh" + `"`, `-H "authorization: token [redacted]"`},
		{"sent Bearer " + alnum + " upstream", "sent Bearer [redacted] upstream"},
		{"postgres://admin:" + "hu@nter2" + "@db.local:5432/app", "postgres://admin:[redacted]@db.local:5432/app"},
		{"id AKIA" + "ABCDEFGHIJKLMNOP.", "id [redacted]."},
		{"AIza" + alnum, "[redacted]"},
		{"ya29." + alnum, "[redacted]"},
		{"GOCSPX-" + alnum, "[redacted]"},
		{"ghp_" + alnum, "[redacted]"},
		{"github_pat_" + alnum, "[redacted]"},
		{"glpat-" + alnum, "[redacted]"},
		{"xox" + "b-123456789012-abcdef", "[redacted]"},
		{"https://hooks.slack.com/services/" + "T000/B000/" + alnum, "https://hooks.slack.com/services/[redacted]"},
		{"sk-" + "ant-api03-" + alnum, "[redacted]"},
		{"sk-" + "proj-" + alnum, "[redacted]"},
		{"sk_" + "live_" + alnum, "[redacted]"},
		{"tskey-" + "auth-kA1b2C3CNTRL-zzzz", "[redacted]"},
		{"cfut_" + alnum, "[redacted]"},
		{"npm_" + alnum, "[redacted]"},
		{"hf_" + alnum, "[redacted]"},
		{"api.telegram.org/bot" + "123456789:AA" + alnum + "/send", "api.telegram.org/bot[redacted]/send"},
		{"lin_api_" + alnum, "[redacted]"},
		{"sbp_" + alnum, "[redacted]"},
		{"PMAK-" + alnum, "[redacted]"},
		{"DB_PASSWORD=" + "correct-horse-battery next", "DB_PASSWORD=[redacted] next"},
		{"export API_TOKEN=" + "abc123def456", "export API_TOKEN=[redacted]"},
		{`{"password": "` + `hunter2!", "user": "bo"}`, `{"password": "[redacted]", "user": "bo"}`},
		{`{\"client_secret\": \"` + `s3cr3tvalue\"}`, `{\"client_secret\": \"[redacted]\"}`},
		{"apiKey: '" + "zzzzyyyy" + "',", "apiKey: '[redacted]',"},
		{"aws_secret_access_key = " + "wJalrXUtnFEMI/K7MDENG/bPxRfiCY", "aws_secret_access_key = [redacted]"},
		{"?access_token=" + "abc123def456&page=2", "?access_token=[redacted]&page=2"},
		{"the password: " + "Tr0ub4dor&3 works", "the password: [redacted]&3 works"},
		{"API key: " + alnum + ".", "API key: [redacted]."},
		{"ENCRYPTION_KEY=" + "abc123def456 DB_PASS=" + "plainwords", "ENCRYPTION_KEY=[redacted] DB_PASS=[redacted]"},
		{"login --password " + "Pa55word! --verbose", "login --password [redacted] --verbose"},
		{"sshpass -p '" + "Pa55word!' ssh host", "sshpass -p '[redacted]' ssh host"},
		{"reset my readarr user pass to " + "Medi" + "aPass1", "reset my readarr user pass to [redacted]"},
		{"use this installer token " + alnum + "12ab", "use this installer token [redacted]"},
		{"the password is " + "Tr0ub4dor" + " and nothing else", "the password is [redacted] and nothing else"},
		{"set the api key to '" + "zzzzyyyy12" + "' first", "set the api key to '[redacted]' first"},
	}
	for _, c := range cases {
		got := Text(c.in)
		if got != c.want {
			t.Errorf("Text(%q) = %q, want %q", c.in, got, c.want)
		}
		if again := Text(got); again != got {
			t.Errorf("not idempotent: %q then %q", got, again)
		}
	}
}

func TestOrdinaryText(t *testing.T) {
	for _, s := range []string{
		"commit 3f2a9c1d8e7b6a5f4c3d2e1f0a9b8c7d6e5f4a3b",
		"id 550e8400-e29b-41d4-a716-446655440000",
		"image nginx@sha256:" + strings.Repeat("ab12", 16),
		"/Users/me/.config/token/secret.yaml:12: bad indent",
		"token_count: 512, max_tokens=4096, tokens: 1234567",
		"added a password_hash column; password_hash: varchar(255)",
		"secretName: my-secret\nsecret: my-app-credentials",
		"password_file: /run/secrets/db\ntoken: /var/run/secrets/token",
		"curl -H \"Authorization: Bearer $API_TOKEN\"",
		"Authorization: Bearer <token>",
		"env:\n  TOKEN: ${{ secrets.X }}\n  API_KEY=${API_KEY}",
		"token := os.Getenv(\"AMERA_TOKEN\")",
		"apiKey: process.env.API_KEY, password: string; Token: cfg.Token,",
		"the token expired and the secret: rotation is documented",
		"reset my password to the old one, the token is not set, pass the token to the worker process",
		"the password is reset, set the key to None, add the token of the request to the log",
		"jangan lupa ganti password ke yang baru, token untuk installer sudah dikirim",
		"pass to the renderer, the secret is out, key of the map is the id",
		"the token expired, add the key for the lock, the secret is out, set password to a new one",
		"password reset email, token count is 512, API key rotation, pass the test suite",
		"basic understanding of bearer authentication",
		"basic configuration/authentication handling",
		"task-runner-configuration-loader-v2 and disk-usage-report-generator1",
		"keyJson.items.value",
		"postgres://user:${DB_PASSWORD}@db/app and http://localhost:8080/a@b",
		"strip the -----BEGIN " + "PRIVATE KEY----- and -----END " + "PRIVATE KEY----- lines",
		`json:"token"`,
		"token: AMERA_TOKEN_FILE",
		"secret: projects/123456/secrets/db",
		"token_url = https://auth.example.com/oauth/token",
		"docker build --secret id=npmrc,src=.npmrc . && gh auth login --token $GH_TOKEN",
		"PUBLISHABLE_KEY=pk_" + "test_abc123, primary_key: user_id1, pass: 2 of 3, the --token flag is required",
	} {
		if got := Text(s); got != s {
			t.Errorf("Text(%q) = %q", s, got)
		}
	}
}

func TestLargeInput(t *testing.T) {
	line := "token_count: 1 password_hash secret -----BEGIN " + "PRIVATE KEY----- bearer basic https://x sk- :AA eyJ ghp_ -----END\n"
	s := strings.Repeat(line, 1<<20/len(line)) + "ghp_" + alnum
	start := time.Now()
	got := Text(s)
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("took %v", d)
	}
	if !strings.HasSuffix(got, redacted) || len(got) != len(s)-len("ghp_"+alnum)+len(redacted) {
		t.Fatal("wrong redaction in large input")
	}
}
