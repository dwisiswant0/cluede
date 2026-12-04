package redact

import (
	"path"
	"regexp"
	"slices"
	"strings"
)

// isSensitivePath reports whether p names a file that commonly holds
// credentials. It is the single table behind both the Read/Write/Edit rule
// and the "sensitive path as a Bash argument" rule. file may use / or \
// separators, and may contain shell globs such as ".env*" or "*.pem".
func isSensitivePath(file string) bool {
	if runtimeEnvAccess.MatchString(file) {
		return false
	}

	file = strings.ReplaceAll(file, `\`, "/")
	rawBase := path.Base(file)

	// A name with blanks is a line of text. Its words may be paths.
	if strings.ContainsAny(rawBase, " \t\n") {
		return slices.ContainsFunc(strings.Fields(rawBase), isSensitivePath)
	}

	base := strings.ToLower(rawBase)

	switch base {
	case ".netrc", ".npmrc", ".pypirc", ".git-credentials",
		"application_default_credentials.json", "credentials.tfrc.json":
		return true
	}

	if isDotEnv(rawBase) || isEnvSuffix(rawBase) || isKeyMaterialName(rawBase) ||
		isCredentialsConfig(base, strings.Contains(file, "/")) {
		return true
	}

	return isConfigPath(strings.ToLower(file))
}

// isConfigPath matches the config files whose base name alone is too common
// to flag, and the environment of a process.
func isConfigPath(lower string) bool {
	return strings.HasSuffix(lower, ".docker/config.json") ||
		strings.HasSuffix(lower, ".kube/config") ||
		strings.HasSuffix("/"+lower, "/gh/hosts.yml") ||
		procEnviron.MatchString(lower)
}

// runtimeEnvAccess matches the environment objects of JavaScript runtimes,
// process.env, import.meta.env, Deno.env and Bun.env, as grep prints them
// or as a regular expression spells them (process\.env\[). They end in
// .env but are not files. A path such as C:\app\process\.env does not
// match: its name follows a separator.
var runtimeEnvAccess = regexp.MustCompile(`(?:^|[^A-Za-z0-9_\\/])(?:process|import\\?\.meta|Deno|Bun)\\?\.env\\*$`)

// procEnviron matches a process's environment on Linux, which holds every
// variable it was started with.
var procEnviron = regexp.MustCompile(`(?:^|/)proc/[^/]+/(?:task/[^/]+/)?environ$`)

// isDotEnv matches .env, .env.local, .envrc, .envrc.local, .env-prod, .env~
// (a backup) and .env* (a glob), except the conventional placeholder
// variants such as .env.example. The name is case-sensitive, so .Env and
// .environment, which are not env files, do not match.
func isDotEnv(base string) bool {
	rest, found := strings.CutPrefix(base, ".env")
	if !found {
		rest, found = strings.CutPrefix(base, ".ENV")
	}

	if !found || !endsEnvName(strings.TrimPrefix(rest, "rc")) {
		return false
	}

	for _, placeholder := range []string{".example", ".sample", ".template"} {
		if strings.HasSuffix(strings.ToLower(base), placeholder) {
			return false
		}
	}

	return true
}

// endsEnvName reports whether what follows .env or .envrc ends the name, or
// is a separator, a backup mark or a glob character.
func endsEnvName(rest string) bool {
	return rest == "" || strings.ContainsAny(rest[:1], ".-_*?[~")
}

// isEnvSuffix matches prod.env and staging.env, except example.env,
// sample.env, template.env and their dotted forms such as app.example.env.
// It is case-sensitive, so that Go and JSON text like .Config.Env is not a
// file.
func isEnvSuffix(base string) bool {
	stem, found := strings.CutSuffix(base, ".env")
	if !found {
		return false
	}

	for _, placeholder := range []string{"example", "sample", "template"} {
		if stem == placeholder || strings.HasSuffix(stem, "."+placeholder) {
			return false
		}
	}

	return true
}

// isKeyMaterialName matches private keys and certificate bundles. The
// extension is lowercase or all capitals, so that Go fields such as s.Key
// are not files, and a name that is only an extension (.key) is not a file.
// A public key (id_rsa.pub) is not a secret.
func isKeyMaterialName(base string) bool {
	if strings.HasSuffix(base, ".pub") {
		return false
	}

	switch ext := path.Ext(base); {
	case ext == base:
	case slices.Contains([]string{".pem", ".key", ".p12", ".pfx"}, strings.ToLower(ext)) &&
		(ext == strings.ToLower(ext) || ext == strings.ToUpper(ext)):
		return true
	}

	for _, prefix := range []string{"id_rsa", "id_ed25519", "id_ecdsa"} {
		if strings.HasPrefix(strings.ToLower(base), prefix) {
			return true
		}
	}

	return false
}

// isCredentialsConfig matches .aws/credentials (a credentials file needs a
// directory), credentials.json, credentials.yaml, .credentials.json and the
// like. credentials.go and credentials_test.go are source code, not secrets.
func isCredentialsConfig(base string, hasDirectory bool) bool {
	name, ext, found := strings.Cut(strings.TrimPrefix(base, "."), ".")
	if name != "credentials" {
		return false
	}

	if !found {
		return hasDirectory
	}

	switch ext {
	case "json", "yaml", "yml", "toml", "ini", "conf", "cfg", "xml", "properties":
		return true
	}

	return false
}
