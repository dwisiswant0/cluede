package redact_test

import (
	"math/rand/v2"
	"strings"
	"testing"

	"go.dw1.io/cluede/internal/redact" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

// tail is 32 characters of the shape that tokens end in.
const tail = "Ab3dKm9Qr5Tv8Xz2Wy7Nc4Lp1Hs6Jd0Q"

func anthropicCases() []textCase {
	return []textCase{
		{
			name: "OAuth access token",
			in:   "CLAUDE_CODE_OAUTH_TOKEN is sk-ant-oat01-" + tail + " ok",
			want: "CLAUDE_CODE_OAUTH_TOKEN is [REDACTED:anthropic-token] ok",
		},
		{
			name: "OAuth refresh token",
			in:   `{"refreshToken":"sk-ant-ort01-` + tail + `"}`,
			want: `{"refreshToken":[REDACTED:assigned-secret]}`,
		},
		{
			name: "admin key",
			in:   "key sk-ant-admin01-" + tail,
			want: "key [REDACTED:anthropic-token]",
		},
		{
			name: "not a token",
			in:   "sk-ant-oat01 and sk-ant-short and task-ant-oat01-" + tail,
			want: "sk-ant-oat01 and sk-ant-short and task-ant-oat01-" + tail,
		},
	}
}

func escapedEnvCases() []textCase {
	return []textCase{
		{
			name: "name after a JSON newline escape",
			in:   `{"content":"PORT=3000\nDB_PASSWORD=hunter2\n"}`,
			want: `{"content":"PORT=3000\nDB_PASSWORD=[REDACTED:env-secret]\n"}`,
		},
		{
			name: "name after a JSON tab escape",
			in:   `{"content":"A=1\tAPI_TOKEN=plainvalue123"}`,
			want: `{"content":"A=1\tAPI_TOKEN=[REDACTED:env-secret]"}`,
		},
		{
			name: "JSON-escaped key and value",
			in:   `{\"API_TOKEN\":\"plainvalue123\"}`,
			want: `{\"API_TOKEN\":[REDACTED:env-secret]}`,
		},
		{
			name: "hash rocket",
			in:   `{"API_TOKEN" => "plainvalue123"}`,
			want: `{"API_TOKEN" => [REDACTED:env-secret]}`,
		},
		{
			name: "YAML block scalar",
			in:   "env:\n  API_TOKEN: |\n    line1secret\n    line2secret\n  OTHER: keep\n",
			want: "env:\n  API_TOKEN: |\n    [REDACTED:env-secret]\n  OTHER: keep\n",
		},
		{
			name: "YAML folded scalar at the end of the text",
			in:   "- API_SECRET: >-\n    abc\n\n    def",
			want: "- API_SECRET: >-\n    [REDACTED:env-secret]",
		},
		{
			name: "YAML block scalar without an indented block",
			in:   "API_TOKEN: |\nPORT: 1\n",
			want: "API_TOKEN: |\nPORT: 1\n",
		},
	}
}

func quotedEnvCases() []textCase {
	return []textCase{
		{
			name: "escaped quote inside a quoted value",
			in:   `DB_PASSWORD="abc\"def123tail" next`,
			want: `DB_PASSWORD=[REDACTED:env-secret] next`,
		},
		{
			name: "unterminated double quote",
			in:   "export API_TOKEN=\"plainvalue123\nnext",
			want: "export API_TOKEN=[REDACTED:env-secret]\nnext",
		},
		{
			name: "unterminated single quote",
			in:   "export API_TOKEN='plainvalue123",
			want: "export API_TOKEN=[REDACTED:env-secret]",
		},
		{
			name: "text after a closed quote stays",
			in:   `API_TOKEN="abc" tail`,
			want: `API_TOKEN=[REDACTED:env-secret] tail`,
		},
	}
}

func referenceCases() []textCase {
	dollarPassword := "$uperS3cret" + "Pw"

	return []textCase{
		{
			name: "secrets that start with a dollar",
			in:   `API_TOKEN='$uperS3cretValue' DB_SECRET="$ecretPassw0rdX" `,
			want: `API_TOKEN=[REDACTED:env-secret] DB_SECRET=[REDACTED:env-secret] `,
		},
		{
			name: "default of a variable expansion is a value",
			in:   "DB_PASSWORD=${POSTGRES_PASSWORD:-Hunter2Hunter2}",
			want: "DB_PASSWORD=[REDACTED:env-secret]",
		},
		{
			name: "URL password that starts with a dollar",
			in:   "postgres://app:" + dollarPassword + "@db/app",
			want: "postgres://app:[REDACTED:url-password]@db/app",
		},
		{
			name: "marker followed by a value",
			in:   "API_TOKEN=[REDACTED:x]plainvalue123",
			want: "API_TOKEN=[REDACTED:env-secret]",
		},
		{
			name: "references",
			in: "A_KEY=$OTHER B_KEY=\"$OTHER\" C_KEY=${OTHER} D_KEY=$(vault read x)\nE_TOKEN: ${{ secrets.X }}\n" +
				`GH_TOKEN="$token" F_KEY=$gh_token G_KEY=${token} H_KEY="$TOKEN2"`,
			want: "A_KEY=$OTHER B_KEY=\"$OTHER\" C_KEY=${OTHER} D_KEY=$(vault read x)\nE_TOKEN: ${{ secrets.X }}\n" +
				`GH_TOKEN="$token" F_KEY=$gh_token G_KEY=${token} H_KEY="$TOKEN2"`,
		},
		{
			name: "own marker",
			in:   `{"A_KEY": [REDACTED:env-secret], "B_KEY": "[REDACTED:github-pat]"}`,
			want: `{"A_KEY": [REDACTED:env-secret], "B_KEY": "[REDACTED:github-pat]"}`,
		},
	}
}

func userinfoAndHeaderCases() []textCase {
	return []textCase{
		{
			name: "URL password that contains an at sign",
			in:   "postgres://app:p@ssw0rdTail@db:5432/app",
			want: "postgres://app:[REDACTED:url-password]@db:5432/app",
		},
		{
			name: "bearer in a Go map",
			in:   "map[Authorization:[Bearer abcdef0123456789]]",
			want: "map[Authorization:[Bearer [REDACTED:authorization-header]]]",
		},
		{
			name: "bearer in a JSON list",
			in:   `{"Authorization":["Bearer abcdef0123456789"]}`,
			want: `{"Authorization":["Bearer [REDACTED:authorization-header]"]}`,
		},
		{
			name: "GitHub token scheme",
			in:   "Authorization: token abcdef0123456789",
			want: "Authorization: token [REDACTED:authorization-header]",
		},
	}
}

func curlCases() []textCase {
	return []textCase{
		{
			// gitleaks' curl-auth-user rule covers these two, and takes the
			// user name along with the password.
			name: "curl -u",
			in:   "curl -s -u admin:s3cretpw https://x.test",
			want: "curl -s -u [REDACTED:curl-auth-user] https://x.test",
		},
		{
			name: "curl --user quoted",
			in:   "curl --user 'admin:s3cretpw' https://x.test",
			want: "curl --user [REDACTED:curl-auth-user] https://x.test",
		},
		{
			name: "curl combined flags",
			in:   "curl -sSu admin:s3cretpw https://x.test",
			want: "curl -sSu admin:[REDACTED:curl-user] https://x.test",
		},
		{
			name: "no password, variable, other program",
			in:   "curl -u admin https://x.test; curl -u admin:$PASS x; go test -run foo:bar",
			want: "curl -u admin https://x.test; curl -u admin:$PASS x; go test -run foo:bar",
		},
	}
}

// assignedSecretCases are code and config keys in lower or camel case, which
// the env-secret rule does not read, assigned a quoted value. The values are
// short or hold punctuation or a stop word, so gitleaks misses them too.
func assignedSecretCases() []textCase {
	return []textCase{
		{
			name: "PHP array, camel case",
			in:   `    'mysqlReportingPassword' => 'Tr0ub|dor=x3',`,
			want: `    'mysqlReportingPassword' => [REDACTED:assigned-secret],`,
		},
		{
			name: "PHP array, snake case",
			in:   `    'sangu_basic_auth_password' => 'hunter2',`,
			want: `    'sangu_basic_auth_password' => [REDACTED:assigned-secret],`,
		},
		{
			name: "PHP array, qualified key",
			in:   `'vt_serverKey' => 'SB-Mid-server-Ab3dKm9Qr5Tv8Xz2', 'vt_clientKey' => 'SB-Mid-client-Ab3dKm9Qr5'`,
			want: `'vt_serverKey' => [REDACTED:assigned-secret], 'vt_clientKey' => [REDACTED:assigned-secret]`,
		},
		{
			name: "Go assignment, short declaration and field",
			in:   "testPassword = \"hunter2\"\ndbPassword := \"hunter2\"\nConfig{Password: \"hunter2\"}",
			want: "testPassword = [REDACTED:assigned-secret]\ndbPassword := [REDACTED:assigned-secret]\n" +
				"Config{Password: [REDACTED:assigned-secret]}",
		},
		{
			name: "JSON and escaped JSON",
			in:   `{"clientSecret":"hunter2"} {\"apiToken\":\"hunter2\"}`,
			want: `{"clientSecret":[REDACTED:assigned-secret]} {\"apiToken\":[REDACTED:assigned-secret]}`,
		},
		{
			name: "keyword argument and PHP variable",
			in:   `connect(password="hunter2"); $db_password = 'hunter2';`,
			want: `connect(password=[REDACTED:assigned-secret]); $db_password = [REDACTED:assigned-secret];`,
		},
	}
}

// assignedSecretEdgeCases cover quoting, key spelling and labels.
func assignedSecretEdgeCases() []textCase {
	return []textCase{
		{
			name: "upper-case names stay with env-secret",
			in:   `DB_PASSWORD: "hunter2"`,
			want: `DB_PASSWORD: [REDACTED:env-secret]`,
		},
		{
			name: "escaped and doubled single quotes",
			in:   `'mysqlPassword' => 'Tr0ub\'dor-x3', password: 'it''s-secret'`,
			want: `'mysqlPassword' => [REDACTED:assigned-secret], password: [REDACTED:assigned-secret]`,
		},
		{
			name: "qualified key spellings",
			in:   `{"apikey":"SB-Mid-server-x","x-api-key":"abc-1","Api_Key":"abc-2"}`,
			want: `{"apikey":[REDACTED:assigned-secret],"x-api-key":[REDACTED:assigned-secret],` +
				`"Api_Key":[REDACTED:assigned-secret]}`,
		},
		{
			name: "env-secret value that runs into a quoted assignment",
			in:   `SMTP_PASSWORD=abc;password='hunter2'`,
			want: `SMTP_PASSWORD=[REDACTED:env-secret]`,
		},
		{
			name: "single-quoted Anthropic token",
			in:   "api_key='sk-ant-api03-" + tail + "'",
			want: "api_key=[REDACTED:assigned-secret]",
		},
		{
			name: "code, references, types and other names",
			in: "this.password=e; params['vt_serverKey']; Password: cfg.DBPassword, password: str\n" +
				`if password == "x" {}; tokenType: "Bearer"; max_tokens: "4096"; passwordLabel: "Password"` + "\n" +
				`password: ""; password: "${DB_PASSWORD}"; secret: "true"; sortKey: "created_at"; publicKey: "abc"`,
			want: "this.password=e; params['vt_serverKey']; Password: cfg.DBPassword, password: str\n" +
				`if password == "x" {}; tokenType: "Bearer"; max_tokens: "4096"; passwordLabel: "Password"` + "\n" +
				`password: ""; password: "${DB_PASSWORD}"; secret: "true"; sortKey: "created_at"; publicKey: "abc"`,
		},
	}
}

// jwt is a synthetic token: {"alg":"HS256"}, {"sub":"1234"} and a signature.
const jwt = "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0In0.Ab3dKm9Qr5Tv8Xz2Wy7Nc4Lp1Hs6Jd0Q"

// jwtCases cover tokens that gitleaks' jwt rule misses: ones that end at & or
// ) in a URL, or that follow a word with no boundary.
func jwtCases() []textCase {
	return []textCase{
		{
			name: "JWT in a query string",
			in:   "https://x.test/dl?jwt=" + jwt + "&a=1",
			want: "https://x.test/dl?jwt=[REDACTED:jwt]&a=1",
		},
		{
			name: "JWT in a Markdown link",
			in:   "[file](https://x.test/f?t=" + jwt + ")",
			want: "[file](https://x.test/f?t=[REDACTED:jwt])",
		},
		{
			name: "JWT right after a word",
			in:   "token" + jwt,
			want: "token[REDACTED:jwt]",
		},
		{
			name: "not a JWT",
			in:   "eyJhbGciOiJIUzI1NiJ9 alone and eyJhbGciOiJIUzI1NiJ9.notjwt",
			want: "eyJhbGciOiJIUzI1NiJ9 alone and eyJhbGciOiJIUzI1NiJ9.notjwt",
		},
	}
}

func TestReviewedContentRules(t *testing.T) {
	t.Parallel()

	redactor := newRedactor(t)

	cases := [][]textCase{
		anthropicCases(), escapedEnvCases(), bareValueCases(), blockHeaderCases(), quotedEnvCases(),
		referenceCases(), userinfoAndHeaderCases(), curlCases(), assignedSecretCases(), assignedSecretEdgeCases(), jwtCases(),
	}

	for _, group := range cases {
		for _, tcase := range group {
			t.Run(tcase.name, func(t *testing.T) {
				t.Parallel()

				got, _ := redactor.Redact(tcase.in, plain())
				if got != tcase.want {
					t.Errorf("got  %q\nwant %q", got, tcase.want)
				}

				if again, _ := redactor.Redact(got, plain()); again != got {
					t.Errorf("not idempotent: %q", again)
				}
			})
		}
	}
}

// gitleaks v8.30.1's global allowlist drops any secret that contains
// "false", starts with "true" or ends with "null"
// (https://github.com/gitleaks/gitleaks/issues/2293).
func TestGitleaksPlaceholderAllowlist(t *testing.T) {
	t.Parallel()

	redactor := newRedactor(t)

	for name, token := range map[string]string{
		"contains false": githubToken("Ab3dfalse" + "Km9Qr5Tv8Xz2Wy7Nc4Lp1Hs6Jd0"),
		"contains FALSE": githubToken("Ab3dFALSE" + "Km9Qr5Tv8Xz2Wy7Nc4Lp1Hs6Jd0"),
		"ends with null": githubToken("Ab3dKm9Qr5Tv8Xz2Wy7Nc4Lp1Hs6Jd0" + "Qnull"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			if len(token) != len("ghp_")+36 {
				t.Fatalf("fixture token has %d characters", len(token))
			}

			got, _ := redactor.Redact("token "+token+" end", plain())
			if strings.Contains(got, token) {
				t.Errorf("secret survived: %q", got)
			}
		})
	}
}

func githubToken(body string) string {
	return "ghp_" + body
}

func TestManyDistinctSecrets(t *testing.T) {
	t.Parallel()

	const (
		count    = 4000
		alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	)

	rng := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // deterministic fixture, not a secret

	var text strings.Builder

	secrets := make([]string, 0, count)

	for range count {
		token := []byte("ghp_")
		for range 36 {
			token = append(token, alphabet[rng.IntN(len(alphabet))])
		}

		secrets = append(secrets, string(token))

		text.WriteString("token " + string(token) + "\n")
	}

	got, stats := newRedactor(t).Redact(text.String(), plain())

	if stats.Total != count {
		t.Errorf("Total = %d, want %d", stats.Total, count)
	}

	for _, secret := range secrets {
		if strings.Contains(got, secret) {
			t.Fatalf("secret survived: %q", secret)
		}
	}
}

func TestToolResultOfAnAlreadyReplacedCall(t *testing.T) {
	t.Parallel()

	redactor := newRedactor(t)

	const output = "output"

	tests := []struct {
		name  string
		event redact.Context
		want  string
	}{
		{"command marker", bashResult("[REDACTED:sensitive-file]"), sensitiveFile},
		{"secret command marker", bashResult("[REDACTED:secret-command]"), secretCommand},
		{"path marker", fileResult("[REDACTED:sensitive-file]"), sensitiveFile},
		{"marker with more text", bashResult("echo [REDACTED:sensitive-file]"), output},
		{"unknown marker", bashResult("[REDACTED:other]"), output},
		{"tool call keeps its text", bashCall("[REDACTED:sensitive-file]"), output},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			t.Parallel()

			if got, _ := redactor.Redact(output, tcase.event); got != tcase.want {
				t.Errorf("got %q, want %q", got, tcase.want)
			}
		})
	}
}

func bareValueCases() []textCase {
	return []textCase{
		{
			name: "backslash-escaped punctuation",
			in:   `export PGPASSWORD=hunter\!2xyzTAIL ok`,
			want: `export PGPASSWORD=[REDACTED:env-secret] ok`,
		},
		{
			name: "escaped dollars",
			in:   `DB_PASSWORD=pa\$\$word123TAIL`,
			want: `DB_PASSWORD=[REDACTED:env-secret]`,
		},
		{
			name: "ANSI-C quoted",
			in:   `export API_TOKEN=$'hunter2xyzTAIL' next`,
			want: `export API_TOKEN=[REDACTED:env-secret] next`,
		},
		{
			name: "ANSI-C quoted with an escaped quote",
			in:   `export API_TOKEN=$'hunter\'2xyzTAIL' next`,
			want: `export API_TOKEN=[REDACTED:env-secret] next`,
		},
		{
			name: "JSON list",
			in:   `{"API_TOKEN":["hunter2xyzTAIL"]}`,
			want: `{"API_TOKEN":[REDACTED:env-secret]}`,
		},
		{
			name: "JSON list of two",
			in:   `{"API_TOKEN": ["hunter2xyzTAIL", "second3xyzTAIL"], "n": 1}`,
			want: `{"API_TOKEN": [REDACTED:env-secret], "n": 1}`,
		},
		{
			name: "a JSON escape still ends the value",
			in:   `{"content":"API_TOKEN=abc123xyz\nPORT=3000\n"}`,
			want: `{"content":"API_TOKEN=[REDACTED:env-secret]\nPORT=3000\n"}`,
		},
	}
}

func blockHeaderCases() []textCase {
	return []textCase{
		{
			name: "comment after the indicator",
			in:   "env:\n  API_TOKEN: | # keep\n    line1secret\n  OTHER: keep\n",
			want: "env:\n  API_TOKEN: | # keep\n    [REDACTED:env-secret]\n  OTHER: keep\n",
		},
		{
			name: "quoted key",
			in:   "\"API_TOKEN\": |\n  line1secret\nX: 1\n",
			want: "\"API_TOKEN\": |\n  [REDACTED:env-secret]\nX: 1\n",
		},
		{
			name: "indentation indicator and chomping",
			in:   "API_TOKEN: |2-\n  line1secret\nX: 1\n",
			want: "API_TOKEN: |2-\n  [REDACTED:env-secret]\nX: 1\n",
		},
		{
			name: "chomping then indentation",
			in:   "API_TOKEN: >+1\n line1secret\nX: 1\n",
			want: "API_TOKEN: >+1\n [REDACTED:env-secret]\nX: 1\n",
		},
		{
			name: "CRLF line ends",
			in:   "API_TOKEN: |\r\n  line1secret\r\n  line2secret\r\nX: 1\r\n",
			want: "API_TOKEN: |\r\n  [REDACTED:env-secret]\r\nX: 1\r\n",
		},
		{
			name: "inside a JSON string",
			in:   `{"content":"env:\n  API_TOKEN: |\n    line1secret\n    line2secret\n  OTHER: keep\n"}`,
			want: `{"content":"env:\n  API_TOKEN: |\n    [REDACTED:env-secret]\n  OTHER: keep\n"}`,
		},
		{
			name: "inside a JSON string, ending the string",
			in:   `{"content":"env:\n  API_TOKEN: |\n    line1secret"}`,
			want: `{"content":"env:\n  API_TOKEN: |\n    [REDACTED:env-secret]"}`,
		},
		{
			name: "a block indicator with no header is redacted",
			in:   "x API_TOKEN: |\n  line1secret",
			want: "x API_TOKEN: [REDACTED:env-secret]\n  line1secret",
		},
	}
}

func TestResultRule(t *testing.T) {
	t.Parallel()

	redactor := newRedactor(t)

	tests := []struct {
		name  string
		event redact.Context
		want  string
	}{
		{"cat", bashResult("cat .env"), ruleFile},
		{"dumper", bashResult("env | sort"), ruleCommand},
		{"sensitive path", fileResult("/p/.env"), ruleFile},
		{"nothing", bashResult("ls"), ""},
		{"no command", bashResult(""), ""},
		{"pem search then cat", bashResult(`grep -rl -- "-----BEGIN OPENSSH PRIVATE KEY-----" ~/src; cat .env`), ruleFile},
		{"assignment then env", bashResult("DB_PASSWORD=x;env"), ruleCommand},
		{"call", bashCall("cat .env"), ruleFile},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			t.Parallel()

			if got := redactor.ResultRule(tcase.event); got != tcase.want {
				t.Errorf("got %q, want %q", got, tcase.want)
			}
		})
	}
}

// A result indexed in a later sync has only the stored command, whose
// content was redacted to the end of its text, so it carries the verdict
// that was computed from the raw command.
func TestResultRuleOnTheResult(t *testing.T) {
	t.Parallel()

	redactor := newRedactor(t)

	const output = "output"

	stored := `grep -rl -- "[REDACTED:private-key]`
	result := func(rule string) redact.Context {
		return redact.Context{Kind: redact.KindToolResult, Tool: toolBash, Path: "", Command: stored, ResultRule: rule}
	}

	tests := []struct {
		name  string
		event redact.Context
		want  string
	}{
		{"no verdict re-analyzes the stored command", result(""), output},
		{"sensitive file", result(ruleFile), sensitiveFile},
		{"secret command", result(ruleCommand), secretCommand},
		{"unknown verdict", result("other"), output},
		{"the path still decides", redact.Context{
			Kind: redact.KindToolResult, Tool: toolRead, Path: dotEnvPath, Command: "", ResultRule: ruleCommand,
		}, sensitiveFile},
		{"a tool call ignores it", redact.Context{
			Kind: redact.KindToolCall, Tool: toolBash, Path: "", Command: stored, ResultRule: ruleCommand,
		}, output},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			t.Parallel()

			if got, _ := redactor.Redact(output, tcase.event); got != tcase.want {
				t.Errorf("got %q, want %q", got, tcase.want)
			}
		})
	}
}
