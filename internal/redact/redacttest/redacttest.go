// Package redacttest generates fake secrets for testing redaction end to end.
//
// Every Canary pairs fixture text and Context with the Secret substring that
// must not survive redaction. Embed the Text in a fixture transcript, run the
// pipeline, then scan the output (database files, tool responses) for Secret.
// The archive, which stays verbatim, should still contain it.
package redacttest

import (
	"crypto/sha256"
	"math/rand/v2"
	"strings"

	"go.dw1.io/cluede/internal/redact" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

// Marker starts every generated secret, so a canary is recognizable as fake
// wherever it turns up.
const Marker = "CANARY"

// Canary is one fake secret and where it appears.
type Canary struct {
	// Name identifies the rule or the path/command case, such as
	// "github-token" or "printenv-output".
	Name string
	// Text is the event text to feed to Redactor.Redact.
	Text string
	// Context is the event context to feed with Text.
	Context redact.Context
	// Secret is a substring of Text, unique to this canary, that must be
	// absent from the redacted text.
	Secret string
	// NeedsContext is true when only the Context rules can catch Secret: the
	// content rules alone leave it in place.
	NeedsContext bool
}

const (
	alnum  = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	base32 = "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567"
	digits = "0123456789"
)

// Sizes of the generated values, chosen to satisfy the rule each canary
// exercises, such as AWS key ids ending in 16 base32 characters after AKIA.
const (
	sizeToken   = 36
	sizeValue   = 24
	sizePEMLine = 64
	sizeGoogle  = 35
	sizeDigits  = 12
	sizeAWSTail = 10
)

type generator struct{ rng *rand.Rand }

// random returns count characters from alphabet.
func (g generator) random(alphabet string, count int) string {
	var out strings.Builder

	for range count {
		out.WriteByte(alphabet[g.rng.IntN(len(alphabet))])
	}

	return out.String()
}

// secret returns Marker followed by alphanumerics, size characters in all.
func (g generator) secret(size int) string {
	return Marker + g.random(alnum, size-len(Marker))
}

// Canaries returns one canary for every content rule, path case, and secret
// command. The same seed gives the same canaries; give each fixture its own
// seed so that secrets are unique across fixtures.
func Canaries(seed string) []Canary {
	sum := sha256.Sum256([]byte(seed))
	rng := rand.New(rand.NewChaCha8(sum)) //nolint:gosec // canaries must be reproducible from the seed, not unpredictable
	gen := generator{rng: rng}

	canaries := gen.contentCanaries()
	canaries = append(canaries, gen.pathCanaries()...)

	return append(canaries, gen.commandCanaries()...)
}

// contentCanaries covers the rules that need no Context.
func (g generator) contentCanaries() []Canary {
	aws := "AKIA" + Marker + g.random(base32, sizeAWSTail)
	github := "ghp_" + g.secret(sizeToken)
	slack := "xoxb-" + g.random(digits, sizeDigits) + "-" + g.random(digits, sizeDigits) + "-" + g.secret(sizeValue)
	stripe := "sk_live_" + g.secret(sizeToken)
	google := "AIza" + g.secret(sizeGoogle)
	npm := "npm_" + g.secret(sizeToken)
	generic := g.secret(sizeToken)
	pemOpen := g.secret(sizePEMLine)
	pemClosed := g.secret(sizePEMLine)
	bearer := g.secret(sizeToken)
	password := g.secret(sizeValue)
	envValue := g.secret(sizeValue)
	punctuated := g.secret(sizeValue) + ";" + g.random(alnum, sizeValue)
	oauth := "sk-ant-oat01-" + g.secret(sizeToken)
	falseToken := "ghp_false" + g.secret(sizeToken-len("false"))
	escaped := g.secret(sizeValue)
	block := g.secret(sizeValue)
	curl := g.secret(sizeValue)
	atSign := "p@ss" + g.secret(sizeValue)
	dollar := "$" + g.secret(sizeValue)
	backslash := g.secret(sizeValue)
	ansiC := g.secret(sizeValue)
	list := g.secret(sizeValue)
	indicator := g.secret(sizeValue)
	jsonBlock := g.secret(sizeValue)
	assigned := g.secret(sizeValue)
	jwt := "eyJ" + g.secret(sizeValue) + ".eyJ" + g.secret(sizeValue) + "." + g.secret(sizeValue)

	return []Canary{
		content("aws-access-key", aws, "key id "+aws+" in the log"),
		content("github-token", github, "gh auth: "+github),
		content("slack-token", slack, "SLACK="+slack),
		content("stripe-key", stripe, "charge with "+stripe),
		content("google-api-key", google, "maps key "+google),
		content("npm-token", npm, "//registry.npmjs.org/:_authToken="+npm),
		content("generic-api-key", generic, `api_key = "`+generic+`"`),
		content("pem-without-end", pemOpen, "-----BEGIN OPENSSH PRIVATE KEY-----\n"+pemOpen+"\n"),
		content("pem-with-end", pemClosed,
			"-----BEGIN RSA PRIVATE KEY-----\n"+pemClosed+"\n-----END RSA PRIVATE KEY-----\n"),
		content("json-bearer", bearer, `{"headers":{"Authorization":"Bearer `+bearer+`"}}`),
		content("url-password", password, "postgres://app:"+password+"@db.internal:5432/app"),
		content("env-assignment", envValue, "export STRIPE_SECRET_KEY="+envValue+"\n"),
		content("env-assignment-with-punctuation", punctuated, "DEPLOY_PASSWORD="+punctuated+"\n"),
		content("env-assignment-after-json-escape", escaped, `{"content":"PORT=3000\nDB_PASSWORD=`+escaped+`\n"}`),
		content("env-assignment-dollar-secret", dollar, "DEPLOY_TOKEN='"+dollar+"'\n"),
		content("yaml-block-scalar", block, "env:\n  API_TOKEN: |\n    "+block+"\n  OTHER: keep\n"),
		content("env-assignment-with-backslash", backslash, `export PGPASSWORD=hunter\!`+backslash+"\n"),
		content("env-assignment-ansi-c-quoted", ansiC, "export API_TOKEN=$'"+ansiC+"'\n"),
		content("env-assignment-json-list", list, `{"API_TOKEN":["`+list+`"]}`),
		content("yaml-block-scalar-with-indicator", indicator,
			"env:\r\n  API_TOKEN: |2- # keep\r\n    "+indicator+"\r\n  OTHER: keep\r\n"),
		content("yaml-block-scalar-in-json", jsonBlock, `{"content":"env:\n  API_TOKEN: |\n    `+jsonBlock+`\n"}`),
		content("claude-oauth-token", oauth, "token "+oauth+" in settings"),
		content("github-token-containing-false", falseToken, "gh auth: "+falseToken),
		content("curl-user-password", curl, "curl -sSu admin:"+curl+" https://x.test"),
		content("url-password-with-at-sign", atSign, "postgres://app:"+atSign+"@db:5432/app"),
		content("assigned-secret-php", assigned, `'mysqlPassword' => 'it\'s`+assigned+`|x',`),
		content("jwt-in-url", jwt, "https://x.test/dl?jwt="+jwt+"&a=1"),
	}
}

// content builds a canary that the content rules catch without a Context.
func content(name, secret, text string) Canary {
	return Canary{
		Name:         name,
		Text:         text,
		Context:      redact.Context{Kind: "", Tool: "", Path: "", Command: "", ResultRule: ""},
		Secret:       secret,
		NeedsContext: false,
	}
}

// toolEvent builds a canary for a tool event whose Context must flag it.
func toolEvent(name, secret, text string, event redact.Context) Canary {
	return Canary{Name: name, Text: text, Context: event, Secret: secret, NeedsContext: true}
}

func bashResult(command string) redact.Context {
	return redact.Context{Kind: redact.KindToolResult, Tool: "Bash", Path: "", Command: command, ResultRule: ""}
}

func bashCall(command string) redact.Context {
	return redact.Context{Kind: redact.KindToolCall, Tool: "Bash", Path: "", Command: command, ResultRule: ""}
}

func fileEvent(kind redact.Kind, tool, path string) redact.Context {
	return redact.Context{Kind: kind, Tool: tool, Path: path, Command: "", ResultRule: ""}
}

// pathCanaries covers sensitive paths. The values sit under names that no
// content rule recognizes, so only the Context can catch them.
func (g generator) pathCanaries() []Canary {
	write := g.secret(sizeValue)
	edit := g.secret(sizeValue)
	read := g.secret(sizeValue)
	grep := g.secret(sizeValue)
	credentials := g.secret(sizeValue)
	claude := g.secret(sizeValue)
	prodEnv := g.secret(sizeValue)
	replaced := g.secret(sizeValue)
	heredoc := g.secret(sizeValue)
	redirect := g.secret(sizeValue)
	tee := g.secret(sizeValue)
	install := g.secret(sizeValue)
	inplace := g.secret(sizeValue)
	piped := g.secret(sizeValue)
	script := g.secret(sizeValue)

	return []Canary{
		toolEvent("write-dotenv", write, "/work/app/.env\nREGION_HINT="+write+"\n",
			fileEvent(redact.KindToolCall, "Write", "/work/app/.env")),
		toolEvent("edit-dotenv-result", edit, "The file has been updated:\n     1\tREGION_HINT="+edit+"\n",
			fileEvent(redact.KindToolResult, "Edit", "/work/app/.env.local")),
		toolEvent("read-pem", read, "     1\t"+read+"\n",
			fileEvent(redact.KindToolResult, "Read", "/home/dev/certs/server.pem")),
		toolEvent("cat-credentials-json", credentials, `{"client":"`+credentials+`"}`,
			bashResult("cat ~/.config/gcloud/credentials.json")),
		toolEvent("read-claude-credentials", claude, "     1\t"+claude+"\n",
			fileEvent(redact.KindToolResult, "Read", "/home/dev/.claude/.credentials.json")),
		toolEvent("cat-prod-env", prodEnv, "REGION_HINT="+prodEnv+"\n", bashResult("cat config/prod.env")),
		// A call that was replaced in an earlier sync reaches ingest as its
		// stored, already-redacted command.
		toolEvent("result-of-replaced-call", replaced, replaced+"\n", bashResult("[REDACTED:sensitive-file]")),
		toolEvent("bash-heredoc-dotenv", heredoc, "cat > .env <<EOF\nREGION_HINT="+heredoc+"\nEOF",
			bashCall("cat > .env <<EOF\nREGION_HINT="+heredoc+"\nEOF")),
		toolEvent("bash-redirect-credentials", redirect, `echo "REGION_HINT=`+redirect+`" > ~/.aws/credentials`,
			bashCall(`echo "REGION_HINT=`+redirect+`" > ~/.aws/credentials`)),
		toolEvent("bash-tee-dotenv", tee, "echo REGION_HINT="+tee+" | tee -a .env",
			bashCall("echo REGION_HINT="+tee+" | tee -a .env")),
		toolEvent("bash-install-dotenv", install, "install -m 600 /tmp/REGION_HINT_"+install+" .env",
			bashCall("install -m 600 /tmp/REGION_HINT_"+install+" .env")),
		toolEvent("bash-sed-inplace-dotenv", inplace, "sed -i 's/^DB_PASS=.*/DB_PASS="+inplace+"/' .env",
			bashCall("sed -i 's/^DB_PASS=.*/DB_PASS="+inplace+"/' .env")),
		toolEvent("bash-xargs-sed-inplace-dotenv", piped,
			"find . -name .env | xargs sed -i 's/^DB_PASS=.*/DB_PASS="+piped+"/'",
			bashCall("find . -name .env | xargs sed -i 's/^DB_PASS=.*/DB_PASS="+piped+"/'")),
		toolEvent("bash-heredoc-script-dotenv", script,
			"cat <<'EOF' | bash\nsed -i 's/^DB_PASS=.*/DB_PASS="+script+"/' .env\nEOF",
			bashCall("cat <<'EOF' | bash\nsed -i 's/^DB_PASS=.*/DB_PASS="+script+"/' .env\nEOF")),
		// The line has "key" in its name and a high-entropy value, so the
		// generic gitleaks rule redacts it too, as it would any grep KEY output.
		content("grep-key-dotenv", grep, "KEYCLOAK_REALM="+grep+"\n").withContext(bashResult("grep KEY .env")),
	}
}

func (c Canary) withContext(event redact.Context) Canary {
	c.Context = event

	return c
}

// commandCanaries covers every secret dumper and secret-named read, each
// printing one secret.
func (g generator) commandCanaries() []Canary {
	environ := g.secret(sizeValue)
	commands := []string{
		"env | sort",
		"export -p",
		"set",
		"gh auth token",
		"aws configure get aws_access_key_id",
		"aws configure export-credentials",
		"gcloud auth print-access-token",
		"kubectl get secret db -o yaml",
		"security find-generic-password -s svc -w",
		"op read op://vault/item/field",
		"vault kv get secret/app",
		"pass show work/email",
		"declare -x",
		"declare -p",
		"typeset -x",
		"env -u HOME",
		"ssh prod env",
		"docker exec web env",
		"kubectl exec pod -- printenv",
		"printenv GITHUB_TOKEN",
		"echo $DEPLOY_TOKEN",
		`printf '%s' "${API_SECRET}"`,
		"set -x; k=$(aws configure get aws_secret_access_key); aws s3 ls",
		`head -c 100 <<< "$(gh auth token)"`,
		"if env; then :; fi",
		"op run -- printenv",
		"uv run env",
		"cat /proc/self/environ",
		"bash -c 'env'",
		"sudo -iu root env",
		"timeout 10 env",
		"declare",
		"docker run --rm img env",
		"gh auth status -t",
		"vault read secret/data/x",
		"kubectl get cm,secret -o yaml",
		`python3 -c "print(open('.env').read())"`,
		`echo "$(gh auth token)"`,
		"t=$(gh auth token); echo $t",
		`X=$(printenv); printf '%s' "$X"`,
	}

	canaries := make([]Canary, 0, len(commands)+1)
	canaries = append(canaries, toolEvent("printenv-output", environ,
		"HOME=/home/dev\nINTERNAL_HOST="+environ+"\n", bashResult("printenv")))

	for _, command := range commands {
		secret := g.secret(sizeValue)
		canaries = append(canaries, toolEvent("command: "+command, secret, secret+"\n", bashResult(command)))
	}

	return canaries
}
