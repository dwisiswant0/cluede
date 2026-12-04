package redact_test

import (
	"slices"
	"strings"
	"sync"
	"testing"

	"go.dw1.io/cluede/internal/redact"            //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
	"go.dw1.io/cluede/internal/redact/redacttest" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

const (
	sensitiveFile = "[REDACTED:sensitive-file]"
	secretCommand = "[REDACTED:secret-command]"

	ruleFile    = "sensitive-file"
	ruleCommand = "secret-command"
	dotEnvPath  = "/p/.env"

	toolBash = "Bash"
	toolRead = "Read"
)

// plain is the Context of text that ingest knows nothing more about.
func plain() redact.Context {
	return redact.Context{Kind: "", Tool: "", Path: "", Command: "", ResultRule: ""}
}

func newRedactor(t *testing.T) *redact.Redactor {
	t.Helper()

	r, err := redact.New()
	if err != nil {
		t.Fatal(err)
	}

	return r
}

func bashResult(command string) redact.Context {
	return redact.Context{Kind: redact.KindToolResult, Tool: toolBash, Path: "", Command: command, ResultRule: ""}
}

func bashCall(command string) redact.Context {
	return redact.Context{Kind: redact.KindToolCall, Tool: toolBash, Path: "", Command: command, ResultRule: ""}
}

func fileResult(path string) redact.Context {
	return redact.Context{Kind: redact.KindToolResult, Tool: toolRead, Path: path, Command: "", ResultRule: ""}
}

func TestCanariesVanish(t *testing.T) {
	t.Parallel()

	redactor := newRedactor(t)

	for _, seed := range []string{"a", "another fixture"} {
		for _, canary := range redacttest.Canaries(seed) {
			t.Run(seed+"/"+canary.Name, func(t *testing.T) {
				t.Parallel()

				checkCanary(t, redactor, canary)
			})
		}
	}
}

func checkCanary(t *testing.T, redactor *redact.Redactor, canary redacttest.Canary) {
	t.Helper()

	if !strings.Contains(canary.Text, canary.Secret) {
		t.Fatalf("canary secret is not in its text: %q", canary.Text)
	}

	got, stats := redactor.Redact(canary.Text, canary.Context)
	if strings.Contains(got, redacttest.Marker) {
		t.Errorf("marker survived:\n%s", got)
	}

	if stats.Total == 0 || !strings.Contains(got, "[REDACTED:") {
		t.Errorf("no redaction reported: %+v, %q", stats, got)
	}

	if again, _ := redactor.Redact(got, canary.Context); again != got {
		t.Errorf("not idempotent:\nfirst:  %q\nsecond: %q", got, again)
	}

	if !canary.NeedsContext {
		return
	}

	// Without the context the content rules must leave the secret, which
	// proves that the context rule did the work above.
	if bare, _ := redactor.Redact(canary.Text, plain()); !strings.Contains(bare, canary.Secret) {
		t.Errorf("content rules alone already redact a NeedsContext canary: %q", bare)
	}
}

func TestCanariesAreUnique(t *testing.T) {
	t.Parallel()

	seen := make(map[string]string)

	for _, seed := range []string{"a", "b"} {
		for _, c := range redacttest.Canaries(seed) {
			if prev, dup := seen[c.Secret]; dup {
				t.Errorf("secret of %s/%s repeats %s", seed, c.Name, prev)
			}

			seen[c.Secret] = seed + "/" + c.Name
		}
	}

	if got, want := redacttest.Canaries("a"), redacttest.Canaries("a"); got[0].Secret != want[0].Secret {
		t.Error("same seed gave different canaries")
	}
}

type textCase struct {
	name string
	in   string
	want string
}

func TestContentRules(t *testing.T) {
	t.Parallel()

	redactor := newRedactor(t)

	cases := slices.Concat(privateKeyCases(), authorizationCases(), urlPasswordCases(), envSecretCases())
	for _, tcase := range cases {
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

func privateKeyCases() []textCase {
	return []textCase{
		{
			name: "PEM to its END",
			in:   "before\n-----BEGIN PRIVATE KEY-----\nAAAA\nBBBB\n-----END PRIVATE KEY-----\nafter",
			want: "before\n[REDACTED:private-key]\nafter",
		},
		{
			name: "PEM without END runs to the end of the text",
			in:   "before\n-----BEGIN EC PRIVATE KEY-----\nAAAA\nBBBB",
			want: "before\n[REDACTED:private-key]",
		},
		{
			name: "PGP block",
			in:   "-----BEGIN PGP " + "PRIVATE KEY BLOCK-----\nAAAA\n-----END PGP PRIVATE KEY BLOCK-----",
			want: "[REDACTED:private-key]",
		},
		{
			name: "public key is not secret",
			in:   "-----BEGIN PUBLIC KEY-----\nAAAA\n-----END PUBLIC KEY-----",
			want: "-----BEGIN PUBLIC KEY-----\nAAAA\n-----END PUBLIC KEY-----",
		},
	}
}

func authorizationCases() []textCase {
	return []textCase{
		{
			name: "bearer header",
			in:   "curl -H 'Authorization: Bearer abcdef0123456789' https://x.test",
			want: "curl -H 'Authorization: Bearer [REDACTED:authorization-header]' https://x.test",
		},
		{
			name: "bearer in JSON",
			in:   `{"Authorization":"Bearer abcdef0123456789"}`,
			want: `{"Authorization":"Bearer [REDACTED:authorization-header]"}`,
		},
		{
			name: "bearer in JSON inside a JSON string",
			in:   `"{\"authorization\": \"Bearer abcdef0123456789\"}"`,
			want: `"{\"authorization\": \"Bearer [REDACTED:authorization-header]\"}"`,
		},
		{
			name: "basic auth",
			in:   "Authorization: Basic dXNlcjpwYXNzd29yZA==",
			want: "Authorization: Basic [REDACTED:authorization-header]",
		},
		{
			name: "placeholders",
			in:   `curl -H "Authorization: Bearer $TOKEN" -H "Authorization: Bearer <token>"`,
			want: `curl -H "Authorization: Bearer $TOKEN" -H "Authorization: Bearer <token>"`,
		},
	}
}

func urlPasswordCases() []textCase {
	userinfo := "deploy:" + "s3cr3tpw"

	return []textCase{
		{
			name: "userinfo password",
			in:   "git clone https://" + userinfo + "@github.com/org/repo.git",
			want: "git clone https://deploy:[REDACTED:url-password]@github.com/org/repo.git",
		},
		{
			name: "empty user",
			in:   "redis://:s3cr3tpw@cache:6379/0",
			want: "redis://:[REDACTED:url-password]@cache:6379/0",
		},
		{
			name: "port and user without a password",
			in:   "http://localhost:8080/path and https://user@host.test/x",
			want: "http://localhost:8080/path and https://user@host.test/x",
		},
		{
			name: "variable as the password",
			in:   "postgres://app:${DB_PASS}@db/app",
			want: "postgres://app:${DB_PASS}@db/app",
		},
	}
}

func envSecretCases() []textCase {
	return []textCase{
		{
			name: "assignment",
			in:   "export STRIPE_SECRET_KEY=whsec_value\nGITHUB_TOKEN=abc123",
			want: "export STRIPE_SECRET_KEY=[REDACTED:env-secret]\nGITHUB_TOKEN=[REDACTED:env-secret]",
		},
		{
			name: "quoted value",
			in:   `DB_PASSWORD="two words" AWS_CREDENTIAL='x y'`,
			want: `DB_PASSWORD=[REDACTED:env-secret] AWS_CREDENTIAL=[REDACTED:env-secret]`,
		},
		{
			name: "JSON",
			in:   `{"env": {"OPENAI_API_KEY": "plainvalue"}}`,
			want: `{"env": {"OPENAI_API_KEY": [REDACTED:env-secret]}}`,
		},
		{
			name: "YAML",
			in:   "env:\n  API_TOKEN: plainvalue\n",
			want: "env:\n  API_TOKEN: [REDACTED:env-secret]\n",
		},
		{
			name: "references and empty values",
			in:   "API_KEY=$OTHER\nAPI_TOKEN: ${{ secrets.X }}\nEMPTY_SECRET=\nNEXT=1",
			want: "API_KEY=$OTHER\nAPI_TOKEN: ${{ secrets.X }}\nEMPTY_SECRET=\nNEXT=1",
		},
		{
			name: "numbers and flags are left alone",
			in: "MAX_OUTPUT_TOKENS=64000 DEBUG_TOKEN=true AUTH_SECRET=off X_KEY=\"\" REQUIRE_PASSWORD=true " +
				`RATE_TOKEN: 0.5; (RETRY_TOKEN=5) {"MAX_TOKENS": 4096} {"MAX_TOKENS": 4096, "n": 1} ` +
				`{"MAX_TOKENS": "4096"} \"MAX_TOKENS\": \"4096\"`,
			want: "MAX_OUTPUT_TOKENS=64000 DEBUG_TOKEN=true AUTH_SECRET=off X_KEY=\"\" REQUIRE_PASSWORD=true " +
				`RATE_TOKEN: 0.5; (RETRY_TOKEN=5) {"MAX_TOKENS": 4096} {"MAX_TOKENS": 4096, "n": 1} ` +
				`{"MAX_TOKENS": "4096"} \"MAX_TOKENS\": \"4096\"`,
		},
		{
			name: "numeric passwords and secrets are redacted",
			in:   "DB_PASSWORD=123456 CLIENT_SECRET=987654 DB_PASSWD=1234 {\"APP_PASSWORD\": \"2468\"}",
			want: "DB_PASSWORD=[REDACTED:env-secret] CLIENT_SECRET=[REDACTED:env-secret] " +
				"DB_PASSWD=[REDACTED:env-secret] {\"APP_PASSWORD\": [REDACTED:env-secret]}",
		},
		{
			name: "nothing after a stop character leaks",
			in:   "PASSWORD=abc;def API_KEY=x)y AUTH_TOKEN=abc,def {\"DB_PASSWORD\": 123456}",
			want: "PASSWORD=[REDACTED:env-secret] API_KEY=[REDACTED:env-secret] AUTH_TOKEN=[REDACTED:env-secret] " +
				"{\"DB_PASSWORD\": [REDACTED:env-secret]",
		},
		{
			name: "values that only start like numbers and flags",
			in:   "API_KEY=64000abc TOKEN=truelove SECRET=1e5x",
			want: "API_KEY=[REDACTED:env-secret] TOKEN=[REDACTED:env-secret] SECRET=[REDACTED:env-secret]",
		},
		{
			name: "names that only look secret",
			in:   "monkey=1 turkey_trot=2 MONKEY=3 KEYBOARD=us SORTKEY",
			want: "monkey=1 turkey_trot=2 MONKEY=3 KEYBOARD=us SORTKEY",
		},
	}
}

func TestNotRedacted(t *testing.T) {
	t.Parallel()

	redactor := newRedactor(t)

	for name, input := range map[string]string{
		"git SHA":            "commit 3f786850e387550fdab836ed7e6dc881de23001b Author: x",
		"short SHA":          "git show 3f78685 -- main.go",
		"UUID":               `{"sessionId":"a1de05ff-b8de-44ad-b272-03d950131891","uuid":"326537636429"}`,
		"sha256 digest":      "sha256:9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08",
		"sha256 in a field":  `"prefix_sha256": "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"`,
		"go identifiers":     "func (r *Redactor) Redact(text string) string { tokenizer := newTokenizer(keyFunc) }",
		"key words in prose": "The primary key of the table is the token count; secret sauce and password policy.",
		"prompt":             "please fix the build and run go test ./...",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			got, stats := redactor.Redact(input, plain())
			if got != input || stats.Total != 0 {
				t.Errorf("redacted benign text:\n got  %q\n want %q", got, input)
			}
		})
	}
}

func TestGitleaksAllowCommentDoesNotSuppress(t *testing.T) {
	t.Parallel()

	secret := redacttest.Canaries("allow")[1].Secret // github-token
	in := "token " + secret + " // gitleaks:allow"

	got, _ := newRedactor(t).Redact(in, plain())
	if strings.Contains(got, secret) {
		t.Errorf("gitleaks:allow suppressed redaction: %q", got)
	}
}

func TestSecretAcrossChunkBoundary(t *testing.T) {
	t.Parallel()

	secret := redacttest.Canaries("chunk")[1].Secret // github-token
	in := strings.Repeat("filler line\n", 700) + "tok " + secret + "\n" + strings.Repeat("more\n", 3000)

	got, stats := newRedactor(t).Redact(in, plain())
	if strings.Contains(got, secret) || stats.Total != 1 {
		t.Errorf("secret mid-text survived or was counted %d times", stats.Total)
	}
}

func TestSecretRepeatedAndOverlapping(t *testing.T) {
	t.Parallel()

	secret := redacttest.Canaries("repeat")[1].Secret // github-token
	in := "a " + secret + " b " + secret + " c GITHUB_TOKEN=" + secret

	got, stats := newRedactor(t).Redact(in, plain())
	if strings.Contains(got, secret) {
		t.Errorf("secret survived: %q", got)
	}

	if stats.Total != 3 {
		t.Errorf("Total = %d, want 3 (merged overlapping matches): %+v", stats.Total, stats.ByRule)
	}
}

func TestStats(t *testing.T) {
	t.Parallel()

	redactor := newRedactor(t)
	empty := plain()

	_, stats := redactor.Redact("A_TOKEN=aaaa B_SECRET=bbbb postgres://u:pw@h/db", empty)
	if stats.Total != 3 || stats.ByRule["env-secret"] != 2 || stats.ByRule["url-password"] != 1 {
		t.Errorf("stats = %+v", stats)
	}

	_, stats = redactor.Redact("cat of .env", fileResult(dotEnvPath))
	if stats.Total != 1 || stats.ByRule["sensitive-file"] != 1 {
		t.Errorf("whole-result stats = %+v", stats)
	}

	if _, stats = redactor.Redact("nothing here", empty); stats.Total != 0 || stats.ByRule != nil {
		t.Errorf("clean text stats = %+v", stats)
	}
}

func TestConcurrentUse(t *testing.T) {
	t.Parallel()

	redactor := newRedactor(t)
	canaries := redacttest.Canaries("concurrent")

	var group sync.WaitGroup

	for range 8 {
		group.Go(func() {
			for _, c := range canaries {
				if got, _ := redactor.Redact(c.Text, c.Context); strings.Contains(got, c.Secret) {
					t.Errorf("%s survived concurrent redaction", c.Name)
				}
			}
		})
	}

	group.Wait()
}

type pathCase struct {
	path string
	want bool
}

func TestSensitivePaths(t *testing.T) {
	t.Parallel()

	redactor := newRedactor(t)

	cases := slices.Concat(envFileCases(), keyFileCases(), credentialsCases(), dotfileCases(), extraPathCases())
	for _, tcase := range cases {
		t.Run(tcase.path, func(t *testing.T) {
			t.Parallel()

			for _, tool := range []string{"Read", "Write", "Edit"} {
				for _, kind := range []redact.Kind{redact.KindToolCall, redact.KindToolResult} {
					event := redact.Context{Kind: kind, Tool: tool, Path: tcase.path, Command: "", ResultRule: ""}

					got, _ := redactor.Redact("file body", event)
					if (got == sensitiveFile) != tcase.want {
						t.Errorf("%s %s: got %q, want sensitive=%v", tool, kind, got, tcase.want)
					}
				}
			}
		})
	}
}

func envFileCases() []pathCase {
	return []pathCase{
		{dotEnvPath, true},
		{".env", true},
		{"/p/.env.local", true},
		{"/p/.env.production", true},
		{"/p/.envrc", true},
		{"/p/.env.example", false},
		{"/p/.env.sample", false},
		{"/p/.env.template", false},
		{"/p/.env.local.example", false},
		{"/p/env.go", false},
		{"/p/environment.md", false},
		{"/p/.ENV", true},
		{"/p/.env-prod", true},
		{"/p/.env_local", true},
		{"/p/.env.ci", true},
		{"/p/.Env", false},
		{"/p/.environment", false},
		{"/p/.envoy.yaml", false},
		{"/p/.envrc.local", true},
		{"/p/.env~", true},
		{"/p/.envrc~", true},
		{"/p/.envrc-prod", true},
	}
}

func keyFileCases() []pathCase {
	return []pathCase{
		{"/c/server.pem", true},
		{"/c/SERVER.PEM", true},
		{"/c/tls.key", true},
		{"/c/store.p12", true},
		{"/c/store.pfx", true},
		{"/c/keyboard.go", false},
		{"/h/.ssh/id_rsa", true},
		{"/h/.ssh/id_rsa.pub", false},
		{"/h/.ssh/id_ed25519.pub", false},
		{"/c/.key", false},
		{"/c/.pem", false},
		{"/c/s.Key", false},
		{"/c/tls.Pem", false},
		{"/c/S.KEY", true},
		{"/h/.ssh/id_ed25519", true},
		{"/h/.ssh/id_ecdsa", true},
		{"/h/.ssh/known_hosts", false},
	}
}

func credentialsCases() []pathCase {
	return []pathCase{
		{"/h/.aws/credentials", true},
		{`C:\Users\dev\.aws\credentials`, true},
		{"/p/credentials", true},
		{"credentials", false},
		{"/p/Credentials.JSON", true},
		{"/p/credentials.json", true},
		{"/p/credentials.yaml", true},
		{"/p/credentials.yml", true},
		{"/p/credentials.toml", true},
		{"/p/credentials.ini", true},
		{"/p/credentials.conf", true},
		{"/p/credentials.cfg", true},
		{"/p/credentials.xml", true},
		{"/p/credentials.properties", true},
		{"/p/credentials.go", false},
		{"/p/credentials_test.go", false},
		{"/p/credentials.md", false},
		{"/p/credentials.tar.gz", false},
		{"/p/user_credentials.json", false},
	}
}

func dotfileCases() []pathCase {
	return []pathCase{
		{"/proc/self/environ", true},
		{"/proc/1234/environ", true},
		{"/proc/*/environ", true},
		{"/proc/self/status", false},
		{"/proc/cpuinfo", false},
		{"/proc/self/environment", false},
		{"/p/environ", false},
		{"/h/.netrc", true},
		{"/h/.npmrc", true},
		{"/h/.pypirc", true},
		{"/h/.git-credentials", true},
		{"/h/.docker/config.json", true},
		{"/h/.kube/config", true},
		{"/p/config.json", false},
		{"/p/config", false},
		{"/p/README.md", false},
		{"", false},
	}
}

func TestPathRuleNeedsToolEvent(t *testing.T) {
	t.Parallel()

	event := redact.Context{Kind: "prompt", Tool: "", Path: dotEnvPath, Command: "", ResultRule: ""}

	got, _ := newRedactor(t).Redact("see .env", event)
	if got != "see .env" {
		t.Errorf("a prompt was replaced: %q", got)
	}
}

func TestEnvExampleIsNotReplaced(t *testing.T) {
	t.Parallel()

	in := "PORT=3000\nNODE_ENV=development\nLOG_LEVEL=debug\n"

	got, stats := newRedactor(t).Redact(in, fileResult("/p/.env.example"))
	if got != in || stats.Total != 0 {
		t.Errorf("got %q, stats %+v", got, stats)
	}
}

type commandCase struct {
	command string
	want    string // "", sensitiveFile or secretCommand
}

func TestSecretCommands(t *testing.T) {
	t.Parallel()

	redactor := newRedactor(t)
	cases := slices.Concat(
		sensitivePathCommands(), otherCommands(),
		dumperCommands(), builtinAndRemoteDumperCommands(), nonDumperCommands(),
		shellProgramCommands(), wrapperCommands(), listAndRunCommands(),
		capturedDumperCommands(), xtraceCommands(), hereStringAndHeredocCommands(), trackingCommands(),
		keywordCommands(), runnerCommands(), falsePositiveCommands(), pipeAndEscapeCommands(),
		runnerScriptCommands(), stdinShellCommands(), remoteCommands(), literalBackslashCommands(), namedFileFalsePositives(),
		commandSubstitutionHeredocCommands(), trackingGapCommands(), ansiQuotedCommands(), discardedOutputCommands(),
		heredocNameReaderCommands(), searchFlagCommands(), quotedSSHCommands(), prefixAssignmentCommands(),
		injectedEnvironmentCommands(), openshiftCommands(), writtenScriptCommands(), printedScriptCommands(),
		feedThroughCommands(), commandFlagCommands(), liveExpansionCommands(), launcherCommands(),
		shellAndWrapperCommands(), launcherHeredocCommands(), wrapperFlagCommands(), sshOptionCommands(),
		attachedGlobCommands(), parallelFlagCommands(), stdinScopeCommands(), writtenInterpreterCommands(),
		sshJoinedCommands(), longNameCommands(), joinedRemoteCommands(), sshFlagCommands(),
	)

	for _, tcase := range cases {
		t.Run(tcase.command, func(t *testing.T) {
			t.Parallel()

			const body = "line one\nline two\n"

			got, stats := redactor.Redact(body, bashResult(tcase.command))

			want := body
			if tcase.want != "" {
				want = tcase.want
			}

			if got != want {
				t.Errorf("got %q, want %q", got, want)
			}

			if (tcase.want != "") != (stats.Total == 1) {
				t.Errorf("stats = %+v", stats)
			}
		})
	}
}

// sensitivePathCommands name a sensitive path as an argument, whatever the
// program.
func sensitivePathCommands() []commandCase {
	return []commandCase{
		{"cat .env", sensitiveFile},
		{"cat /p/.env.local", sensitiveFile},
		{"grep KEY .env", sensitiveFile},
		{"grep -n 'KEY' ./config/.env.production", sensitiveFile},
		{"sed -n 1,5p .env", sensitiveFile},
		{"awk '{print $1}' .env", sensitiveFile},
		{"jq . ~/.docker/config.json", sensitiveFile},
		{"xxd id_rsa | head", sensitiveFile},
		{"base64 < .env", sensitiveFile},
		{"base64 <.env", sensitiveFile},
		{"cp .env /dev/stdout", sensitiveFile},
		{"source .env && echo ok", sensitiveFile},
		{". ./.env", sensitiveFile},
		{"cat server.pem", sensitiveFile},
		{"head -c 100 ~/.ssh/id_ed25519", sensitiveFile},
		{"cat ~/.aws/credentials", sensitiveFile},
		{"cat credentials.json", sensitiveFile},
		{"cat credentials", ""},
		{"cat ~/.kube/config", sensitiveFile},
		{"cat ~/.netrc ~/.npmrc", sensitiveFile},
		{"docker run --env-file=.env img", sensitiveFile},
		{"docker run --env-file .env img", sensitiveFile},
		{"git show HEAD:.env", sensitiveFile},
		{"scp host:.aws/credentials .", sensitiveFile},
		{"cat /proc/self/environ", sensitiveFile},
		{"tr '\\0' '\\n' < /proc/1234/environ", sensitiveFile},
		{"cat .env*", sensitiveFile},
		{"cat *.pem", sensitiveFile},
		{`bash -c "cat .env"`, sensitiveFile},
		{`ssh host 'cat ~/.aws/credentials'`, sensitiveFile},
		{`echo "$(cat .env)"`, sensitiveFile},
		{"echo $(cat .env)", sensitiveFile},
		{"echo `cat .env`", sensitiveFile},
		{"ls && cat\t.env", sensitiveFile},
		{"ls\ncat .env", sensitiveFile},
		{`echo ".env is ignored"`, sensitiveFile}, // quoted words are analyzed as commands too
	}
}

func otherCommands() []commandCase {
	return []commandCase{
		{"cat .env.example", ""},
		{"cat .env.sample .env.template", ""},
		{"cat credentials.go", ""},
		{"go test ./... -run TestCredentials credentials_test.go", ""},
		{"cat README.md", ""},
		{"ls -la ~/.ssh", ""},
		{"git status", ""},
		{"cat /proc/cpuinfo /proc/self/status", ""},
		{"", ""},
	}
}

func dumperCommands() []commandCase {
	return []commandCase{
		{"env", secretCommand},
		{"printenv", secretCommand},
		{"env | sort", secretCommand},
		{"env | grep -i token", secretCommand},
		{"printenv | head", secretCommand},
		{"cd /tmp && env", secretCommand},
		{"ls; printenv; pwd", secretCommand},
		{"echo hi\nenv", secretCommand},
		{"env 2>&1 | sort", secretCommand},
		{"env 2> /dev/null | cat", secretCommand},
		{"/usr/bin/env", secretCommand},
		{"sudo env", secretCommand},
		{"sudo -u root printenv", secretCommand},
		{"FOO=1 env", secretCommand},
		{"command printenv", secretCommand},
		{"export -p", secretCommand},
		{"export", secretCommand},
		{"set", secretCommand},
		{"set | grep TOKEN", secretCommand},
		{`bash -c "env | sort"`, secretCommand},
		{"echo $(env)", secretCommand},
		{"gh auth token", secretCommand},
		{"gh auth token --hostname github.com", secretCommand},
		{"aws configure get aws_secret_access_key", secretCommand},
		{"aws configure get aws_access_key_id --profile x", secretCommand},
		{"aws configure export-credentials --format env", secretCommand},
		{"gcloud auth print-access-token", secretCommand},
		{"gcloud auth print-identity-token", secretCommand},
		{"gcloud auth application-default print-access-token", secretCommand},
		{"kubectl get secret db -o yaml", secretCommand},
		{"kubectl get secrets -n prod", secretCommand},
		{"kubectl -n prod get secret/db -o json", secretCommand},
		{"security find-generic-password -s svc -w", secretCommand},
		{"security find-internet-password -s svc", secretCommand},
		{"op read op://vault/item/field", secretCommand},
		{"vault kv get secret/app", secretCommand},
		{"pass show work/email", secretCommand},
	}
}

// builtinAndRemoteDumperCommands list the environment through shell
// builtins, env options, or a remote shell, or read one secret-named
// variable.
func builtinAndRemoteDumperCommands() []commandCase {
	return []commandCase{
		{"declare -x", secretCommand},
		{"declare -p", secretCommand},
		{"declare -xp", secretCommand},
		{"typeset -x", secretCommand},
		{"typeset -p", secretCommand},
		{"env -u X", secretCommand},
		{"env -0", secretCommand},
		{"env --unset=X", secretCommand},
		{"env -u X -u Y", secretCommand},
		{"ssh prod env", secretCommand},
		{"ssh -i key prod printenv", secretCommand},
		{"ssh prod env | sort", secretCommand},
		{"docker exec web env", secretCommand},
		{"docker exec -it web printenv", secretCommand},
		{"docker compose exec app env", secretCommand},
		{"kubectl exec pod -- env", secretCommand},
		{"kubectl exec -it pod -c app -- printenv", secretCommand},
		{"printenv GITHUB_TOKEN", secretCommand},
		{"printenv HOME API_KEY", secretCommand},
		{"echo $GITHUB_TOKEN", secretCommand},
		{`echo "${DB_PASSWORD}"`, secretCommand},
		{`printf '%s' "$AWS_SECRET_ACCESS_KEY"`, secretCommand},
		{`echo "token=$DEPLOY_TOKEN"`, secretCommand},
	}
}

func nonDumperCommands() []commandCase {
	return []commandCase{
		{"env K=V cmd", ""},
		{"env FOO=bar go test ./...", ""},
		{"printenv HOME", ""},
		{"declare -f", ""},
		{"declare -x FOO=bar", ""},
		{"declare -p FOO", ""},
		{"declare FOO=1", ""},
		{"typeset -i count", ""},
		{"env -u X cmd", ""},
		{"env -i FOO=bar cmd", ""},
		{"env -- ls", ""},
		{"ssh prod ls", ""},
		{"ssh prod printenv HOME", ""},
		{"ssh prod", ""},
		{"ssh env", ""},
		{"docker exec web ls", ""},
		{"docker exec env", ""},
		{"docker exec -it web sh", ""},
		{"kubectl exec pod -- printenv HOME", ""},
		{"kubectl exec pod -- ls", ""},
		{"echo $PATH", ""},
		{`echo "${HOME}/bin"`, ""},
		{`printf '%s' "$PWD"`, ""},
		{"echo hello", ""},
		{"printenv HOME PATH", ""},
		{"sudo printenv HOME", ""},
		{"docker inspect web", ""},
		{"docker inspect --format '{{.Config.Env}}' web", ""},
		{"export FOO=bar", ""},
		{"set -e", ""},
		{"set -euo pipefail", ""},
		{"echo env", ""},
		{"echo printenv set", ""},
		{"which env", ""},
		{"git commit -m 'fix env handling'", ""},
		{"git commit -m 'set up the env'", ""},
		{"gh auth status", ""},
		{"gh pr list", ""},
		{"aws s3 ls", ""},
		{"aws configure list", ""},
		{"gcloud auth list", ""},
		{"kubectl get pods", ""},
		{"kubectl describe pod secret-reader", ""},
		{"security list-keychains", ""},
		{"vault status", ""},
		{"vault kv list secret/", ""},
		{"op item list", ""},
		{"pass init me", ""},
		{"go env GOPATH", ""},
		{"go env", ""},
		{"go build ./... # env", ""},
		{"env # a comment does not hide it", secretCommand},
	}
}

func TestBashToolCallKeepsItsCommand(t *testing.T) {
	t.Parallel()

	in := "cat .env && printenv"
	c := redact.Context{Kind: redact.KindToolCall, Tool: toolBash, Path: "", Command: in, ResultRule: ""}

	if got, _ := newRedactor(t).Redact(in, c); got != in {
		t.Errorf("tool_call text changed: %q", got)
	}
}

// writingCommands are Bash calls whose text must not survive: they write a
// sensitive file or name one to a program that is not a known reader.
func writingCommands() []string {
	return []string{
		"cat > .env <<EOF\nFOO=bar\nEOF",
		"cat <<EOF >> ~/.aws/credentials\n[default]\nEOF",
		"cat <<EOF > ~/.aws/credentials\n[default]\nEOF",
		"tee .env <<EOF\nFOO=bar\nEOF",
		"cp x .env",
		"mv build/out ~/.ssh/id_rsa",
		"install -m 600 x .env.local",
		"cp -r a b .env",
		"dd if=/dev/zero of=.env",
		"echo FOO=bar &> .env",
		"echo FOO=bar >| .env",
		"echo FOO=bar 2> .env",
		"sed -i 's/^DB_PASS=.*/DB_PASS=hunter2xyzTAIL/' .env",
		"perl -pi -e 's/x/DB_PASS=hunter2xyzTAIL/' .env",
		"ex -sc '%s/x/DB_PASS=hunter2xyzTAIL/|x' .env",
		`python3 -c "open('.env','a').write('DB_PASS=hunter2xyzTAIL')"`,
		"python3 - <<'EOF'\nopen('.env','a').write('DB_PASS=hunter2xyzTAIL')\nEOF",
		"python - <<EOF\nopen('.env').read()\nEOF",
		"echo DB_PASS=hunter2xyzTAIL | sponge .env",
		"cp <(echo DB_PASS=hunter2xyzTAIL) .env",
		"sudo -u app sed -i s/a/b/ .env",
		"bash -c 'sed -i s/a/b/ .env'",
		"chmod 600 .env",
		"source .env",
		"git commit -m 'stop reading .env'",
	}
}

// writingPipeCommands: a sensitive path travels through a pipe or a script
// to a command that is not a reader, or a reader has a flag that writes.
func writingPipeCommands() []string {
	return []string{
		"find . -name .env | xargs sed -i 's/^DB_PASS=.*/DB_PASS=hunter2xyzTAIL/'",
		"find . -name .env | parallel -j4 sed -i s/a/b/ {}",
		"ls .env | while read f; do echo \"A=1\" > \"$f\"; done",
		"find . -name '.env*' | xargs -I{} sh -c 'echo x >> {}'",
		"ls .env | sudo xargs -n1 sed -i s/a/b/",
		"cat .env | tee out | xargs sed -i s/a/b/",
		"ls .env | while read f; do while read g; do sed -i s/a/b/ \"$f\"; done; done",

		"grep -l DB_PASS .env | xargs sed -i 's/a/b/'",
		"ls .env | while read f; do sed -i 's/a/b/' \"$f\"; done",
		"for f in .env .env.local; do sed -i s/a/b/ \"$f\"; done",
		"sort -o .env .env",
		"uniq .env out.txt",
		"cat <<'EOF' | bash\nsed -i 's/x/DB_PASS=hunter2xyzTAIL/' .env\nEOF",
		"cat <<EOF | sh -s\nsed -i s/x/y/ .env\nEOF",
		"cat <<EOF | sed s/a/b/ | sudo bash\nsed -i s/x/y/ .env\nEOF",
		"cat <<'EOF' | python3\nopen('.env', 'w').write('x')\nEOF",
		"cat <<'EOF' | node\nrequire('fs').writeFileSync('.env', 'x')\nEOF",
		"cat <<'EOF' | python3 -\nopen('.env', 'w').write('x')\nEOF",
		"cat <<< 'sed -i s/x/y/ .env' | sh -s",
		"cat <<< \"sed -i s/x/y/ .env\" | bash",
		"bash <<< \"sed -i s/x/y/ .env\"",
		"echo \"sed -i s/x/y/ .env\" | bash",
		"xxd -r -p x.hex .env",
		"xxd .env out.hex",
		"git diff --output=out.patch .env",
		"git show --output out.txt HEAD:.env",
		"git log --output=x.txt -- .env",
		"git format-patch --output-directory out -1 -- .env",
		"less -o out.txt .env",
		"less -O out.txt .env",
		"less -io out.txt .env",
		"tree -o out.txt .env",
		`python3 -c "open('.env', 'a').write(x)"`,
		`ssh host "sed -i s/a/b/ .env"`,
		"cat <<EOF | tee -a .env\nFOO=bar\nEOF",
		`echo "FOO=bar" > .env`,
		"echo FOO=bar>.env",
		"echo FOO=bar >>.env.local",
		"echo FOO=bar | tee .env",
		"echo FOO=bar | tee -a ~/.npmrc",
		`bash -c "echo FOO=bar > .env"`,
	}
}

// writingFlowCommands are Bash calls that write a sensitive file through a
// group, a variable, a script file, a hook or a quoted word.
func writingFlowCommands() []string {
	return []string{
		"cat <<'EOF' | xargs sed -i s/a/b/\n.env\nEOF",
		"ls .env | { read f; sed -i s/a/b/ \"$f\"; }",
		"while read f; do sed -i s/a/b/ \"$f\"; done < <(find . -name .env)",
		"ls .env | bash -c 'while read f; do sed -i s/a/b/ \"$f\"; done'",
		"ls .env | sh -c 'xargs sed -i s/a/b/'",
		"files=$(find . -name .env); sed -i s/a/b/ $files",
		"mapfile -t fs < <(find . -name .env); sed -i s/a/b/ \"${fs[@]}\"",
		"for f in $(find . -name .env); do sed -i s/a/b/ \"$f\"; done",
		"xxd -r -p - .env",
		"git -c core.pager='sed -i s/a/b/' diff .env",
		"git grep -O'sed -i s/a/b/' KEY .env",
		"rg --pre 'sed -i s/a/b/' KEY .env",
		"LESSOPEN='|sed -i s/a/b/ %s' less .env",
		"cat > run.sh <<'EOF'\nsed -i s/a/b/ .env\nEOF\nsh run.sh",
		"echo x 1>.env",
		"echo x &>.env",
		"echo x >|.env",
		"sed -i s/a/b/ $'.env'",
		"sed -i s/a/b/ $\".env\"",
		"sed -i s/a/b/ $'\\x2eenv'",
		"docker exec c sed -i s/a/b/ .env",
	}
}

// readingCommands name a sensitive file only to read it, so their text stays.
func readingCommands() []string {
	return []string{
		"cat .env",
		"cat .env > out.txt",
		"cat .env 2>&1 | head",
		"grep KEY .env | sort",
		"cat <<EOF > notes.txt\nhello\nEOF",
		"echo hi > .env.example",
		"echo hi | tee notes.txt",
		"cat > credentials.go <<EOF\npackage x\nEOF",
		"git commit -F - <<EOF\nstop reading .env\nEOF",
		"cat .env <<EOF\nx\nEOF",
		"cp .env backup.txt",
		"cp .env.example .env.sample",
		"mv a b",
		"dd if=.env of=out.bin",
		"install x /usr/local/bin/x",
		"less .env",
		"head -n1 .env",
		"tail -f .env",
		"rg KEY .env",
		"zgrep KEY .env.gz",
		"wc -l .env",
		"ls -la .env",
		"stat .env",
		"file .env",
		"diff .env .env.example",
		"cmp .env .env.bak",
		"md5sum .env",
		"shasum -a 256 .env",
		"sha256sum .env",
		"git diff .env",
		"git status -- .env",
		"git log -p -- .env",
		"git show HEAD:.env",
		"git add .env",
		"git rm --cached .env",
		"git check-ignore -v .env",
		"test -f .env",
		"[ -f .env ] && echo yes",
		"if [ -f .env ]; then echo yes; fi",
		"realpath .env",
		"readlink -f .env",
		"dirname .env",
		"basename .env",
		"bash -c 'cat .env'",
		`bash -c "grep 'a b' .env"`,
		"sudo cat .env",
		"cat .env | grep KEY | sort",
		"find . -name .env",
	}
}

// readingPipeCommands: pipes and scripts that only read.
func readingPipeCommands() []string {
	return []string{
		"cd /app && cat .env | head",
		"test -f .env && source ./setup",
		"cat .env | sed 's/=.*//' | sort | uniq -c",
		"ls .env | while read f; do echo \"$f\"; done",
		"git diff .env | head",
		"find . -name .env | wc -l",
		"cat .env | bash -c 'wc -c'",
		"cat <<'EOF' | cat\nsed -i s/x/y/ .env\nEOF",
		"cat .env | sort | uniq -c",
		"cat .env | cut -d= -f1 | tr a-z A-Z",
		"ls .env | while read f; do cat \"$f\"; done",
		"find . -name .env | xargs cat",
		"ls .env | while read f; do cat \"$f\"; done; sed -i s/a/b/ other",
		"cat .env | xargs -n1 echo",
		"find . -name .env | xargs -I{} cat {}",
		"find . -name .env | xargs -0 grep KEY",
		"ls .env | while read f; do cat \"$f\" | head; done",
		"ls .env | xargs -n 1 git diff --",
		"find . -name .env | xargs xxd -l 16",
		"find . -name .env | xargs grep KEY",
		"git status -- .env && echo done",
		"sleep 1; cat .env",
		"[ -f .env ] && echo yes || echo no",
		`ssh host "cat .env"`,
		"bash -c 'cat .env' | head",
		"xxd .env",
		"xxd -r .env",
		"xxd -p .env | head",
		"git diff .env",
		"less -N .env",
		"tree -a",
		"cat <<'EOF' | bash\ncat .env\nEOF",
		"cat <<'EOF' | head\nsed -i s/x/y/ .env\nEOF",
		"cat <<'EOF' | python3\nprint(1)\nEOF",
		"cat <<'EOF' | python3\nprint(cfg.env, e.Key)\nEOF",
		"cat <<< \"sed -i s/x/y/ .env\" | head",
	}
}

// readingFlowCommands: groups, variables, hooks that are not set, quoted
// redirections and words that only read.
func readingFlowCommands() []string {
	return []string{
		"ls .env | { read f; cat \"$f\"; }",
		"files=$(find . -name .env); cat $files",
		"mapfile -t fs < <(find . -name .env); wc -l \"${fs[@]}\"",
		"while read f; do cat \"$f\"; done < <(find . -name .env)",
		"ls .env | bash -c 'while read f; do cat \"$f\"; done'",
		"for f in $(find . -name .env); do cat \"$f\"; done",
		"xxd -r -p x.hex",
		"git -C dir diff .env",
		"git grep KEY .env",
		"rg KEY .env",
		"grep -c 'x>' .env",
		"grep 'jobs.<id>.env' wf.yml",
		"cat .env 2>&1",
		"cat .env >&2",
		"cat $'.env'",
		"cat <<'EOF' > notes.md\nsee .env and cert.pem\nEOF",
		"python3 - <<'EOF'\nprint(e.Key, cfg.env, s.key)\nEOF",
		"python3 -c 'print(s.key, cfg.env)'",
		"grep -n credentials src/",
		"grep -e .env docs/",
		"rg 'id_rsa' .",
		"git log --grep=credentials",
		"git grep -e .pem",
		"jq '.[] | .key' data.json",
		"cat ~/.ssh/id_ed25519.pub",
		"bash <<< \"cat .env\"",
	}
}

func TestBashToolCallThatWritesASensitiveFile(t *testing.T) {
	t.Parallel()

	redactor := newRedactor(t)

	for _, command := range slices.Concat(writingCommands(), writingPipeCommands(), writingFlowCommands()) {
		got, stats := redactor.Redact(command+"\nsome description", bashCall(command))
		if got != sensitiveFile || stats.ByRule["sensitive-file"] != 1 {
			t.Errorf("%q: got %q, %+v", command, got, stats)
		}
	}

	for _, command := range slices.Concat(readingCommands(), readingPipeCommands(), readingFlowCommands()) {
		if got, _ := redactor.Redact(command, bashCall(command)); got != command {
			t.Errorf("%q: text changed to %q", command, got)
		}
	}
}

func TestBashToolCallStillRunsContentRules(t *testing.T) {
	t.Parallel()

	in := "export DEPLOY_TOKEN=abcdef123456 && ./deploy"
	c := redact.Context{Kind: redact.KindToolCall, Tool: toolBash, Path: "", Command: in, ResultRule: ""}

	got, _ := newRedactor(t).Redact(in, c)
	if strings.Contains(got, "abcdef123456") {
		t.Errorf("secret survived: %q", got)
	}
}

func TestContentRulesBackstopWholeResult(t *testing.T) {
	t.Parallel()

	// A command that is not flagged still gets content redaction.
	secret := redacttest.Canaries("backstop")[1].Secret // github-token

	got, _ := newRedactor(t).Redact("out: "+secret, bashResult("echo $SECRET_THING"))
	if strings.Contains(got, secret) {
		t.Errorf("secret survived: %q", got)
	}
}

func TestEmptyText(t *testing.T) {
	t.Parallel()

	got, stats := newRedactor(t).Redact("", plain())
	if got != "" || stats.Total != 0 {
		t.Errorf("got %q, %+v", got, stats)
	}
}

// A here-document that only mentions a sensitive path keeps its call text,
// while its result, which may hold the file, is still replaced.
func TestHeredocThatOnlyMentionsASensitiveFile(t *testing.T) {
	t.Parallel()

	redactor := newRedactor(t)
	command := "git commit -F - <<'EOF'\nstop reading .env\nEOF"

	if got, stats := redactor.Redact(command, bashCall(command)); got != command || stats.Total != 0 {
		t.Errorf("call text: got %q, %+v", got, stats)
	}

	if got, _ := redactor.Redact("FOO=bar\n", bashResult(command)); got != sensitiveFile {
		t.Errorf("result: got %q", got)
	}
}

// A call that names a sensitive path with a program that is not a known
// reader keeps nothing: the program may write the secret into the file.
func TestBashToolCallKeepsOnlyReaders(t *testing.T) {
	t.Parallel()

	command := "sed -i 's/^DB_PASS=.*/DB_PASS=hunter2xyzTAIL/' .env"
	in := command + "\nrewrite the password"

	got, stats := newRedactor(t).Redact(in, bashCall(command))
	if got != sensitiveFile || stats.ByRule["sensitive-file"] != 1 {
		t.Errorf("got %q, %+v", got, stats)
	}
}
