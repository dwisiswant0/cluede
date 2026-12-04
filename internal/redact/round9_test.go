package redact_test

import "strings"

// Cases of the v9 round: names and scripts that reach a program through a
// read loop, an unusual flag or a quoted command line, and the exemptions
// that must stay narrow. The shapes are synthetic.

// heredocNameReaderCommands: names that a here-document lists and a program
// reads through xargs or a loop name the file.
func heredocNameReaderCommands() []commandCase {
	return []commandCase{
		{"cat <<'EOF' | xargs cat\n.env\nEOF", sensitiveFile},
		{"xargs cat <<'EOF'\n.env\nEOF", sensitiveFile},
		{"cat <<'EOF' | xargs -n1 cat\n.env\nEOF", sensitiveFile},
		{"cat <<'EOF' | xargs grep -h ''\n.env\nEOF", sensitiveFile},
		{"cat <<'EOF' | while read f; do cat \"$f\"; done\n.env\nEOF", sensitiveFile},
		{"while read f; do cat \"$f\"; done <<'EOF'\n.env\nEOF", sensitiveFile},
		{"cat <<'EOF' | tee list.txt\n.env\nEOF", sensitiveFile},
		{"cat <<EOF > notes.md\nsee .env\nEOF", ""},
		{"tee notes.md <<'EOF'\nsee .env\nEOF", ""},
		{"cat > notes.md <<'EOF'\nsee .env\nEOF", ""},
	}
}

// searchFlagCommands: the value of a glob flag is a file name, not the
// pattern, and a flag that is not known leaves no operand exempt.
func searchFlagCommands() []commandCase {
	return []commandCase{
		{"rg -g '.env*' X", sensitiveFile},
		{"rg -g .env K", sensitiveFile},
		{"rg --hidden -g '*.env' -n P", sensitiveFile},
		{"rg --glob .env P", sensitiveFile},
		{"rg --iglob=.env P", sensitiveFile},
		{"grep -r --include .env P .", sensitiveFile},
		{"grep -r --include=.env P .", sensitiveFile},
		{"grep -r --exclude-dir .aws/credentials P .", sensitiveFile},
		{"ag -G .env P", sensitiveFile},
		{"rg --frobnicate .env KEY", sensitiveFile},
		{"grep --frobnicate .env KEY", sensitiveFile},
		{"git grep --frobnicate .env KEY", sensitiveFile},
		{"rg -g '*.go' id_rsa .", ""},
		{"grep -r --include '*.go' credentials .", ""},
		{"rg -n --hidden .env", ""},
		{"rg -A 3 .key src/", ""},
	}
}

// quotedSSHCommands: a command line given to ssh as one word reads stdin.
func quotedSSHCommands() []commandCase {
	return []commandCase{
		{"ssh host 'bash -s' <<'EOF'\nenv\nEOF", secretCommand},
		{"ssh host \"bash -s\" <<'EOF'\nenv\nEOF", secretCommand},
		{"ssh host 'sudo -i' <<'EOF'\nenv\nEOF", secretCommand},
		{"ssh host 'sudo bash' <<'EOF'\nenv\nEOF", secretCommand},
		{"ssh host 'cd /app && bash' <<'EOF'\nenv\nEOF", secretCommand},
		{"cat <<'EOF' | ssh host 'grep -v x | bash'\nenv\nEOF", secretCommand},
		{"docker exec c 'cd /app && sh' <<'EOF'\nenv\nEOF", secretCommand},
		{"ssh host 'cd /app && ls' <<'EOF'\nenv\nEOF", ""},
	}
}

// prefixAssignmentCommands: a variable set for one command holds the secret
// that its value expands.
func prefixAssignmentCommands() []commandCase {
	return []commandCase{
		{"t=$(gh auth token); T=\"$t\" sh -c 'echo $T'", secretCommand},
		{"t=$(gh auth token); T=$t printenv T", secretCommand},
		{"t=$(gh auth token); env T=$t sh -c 'echo $T'", secretCommand},
		{"T=\"$GH_TOKEN\" sh -c 'echo $T'", secretCommand},
		{"T=$(gh auth token) printenv T", secretCommand},
		{"T=$(date) sh -c 'echo $T'", ""},
		{"T=x sh -c 'echo $T'", ""},
		{"t=$(gh auth token); T=\"$t\" sh -c 'echo hi'", ""},
	}
}

// injectedEnvironmentCommands: a runner puts the secrets of a project in the
// environment of the shell that it starts.
func injectedEnvironmentCommands() []commandCase {
	return []commandCase{
		{"op run -- sh -c 'echo $APP_CONN'", secretCommand},
		{"op run -- sh <<'EOF'\nprintenv APP_CONN\nEOF", secretCommand},
		{"uv run sh -c 'printenv X'", secretCommand},
		{"doppler run -- bash -c 'echo \"$APP_CONN\"'", secretCommand},
		{"op run -- sh -c 'echo hi'", ""},
		{"docker exec c sh -c 'echo $APP_CONN'", ""},
		{"docker exec c sh -c 'printenv HOME'", ""},
	}
}

// openshiftCommands: oc rsh runs its command in the pod.
func openshiftCommands() []commandCase {
	return []commandCase{
		{"oc rsh pod <<'EOF'\nenv\nEOF", secretCommand},
		{"oc rsh pod env", secretCommand},
		{"oc rsh -c app pod env", secretCommand},
		{"oc rsh pod printenv DB_PASSWORD", secretCommand},
		{"oc rsh pod ls", ""},
		{"oc rsh pod <<'EOF'\nls\nEOF", ""},
	}
}

// writtenScriptCommands: a script that a here-document wrote, run by a
// redirection, a pipe or an interpreter.
func writtenScriptCommands() []commandCase {
	return []commandCase{
		{"cat > run.sh <<'EOF'\nenv\nEOF\nbash < run.sh", secretCommand},
		{"cat > run.sh <<'EOF'\nenv\nEOF\nbash -s < run.sh", secretCommand},
		{"cat > run.sh <<'EOF'\nenv\nEOF\nssh host bash -s < run.sh", secretCommand},
		{"cat > run.sh <<'EOF'\nenv\nEOF\ncat run.sh | bash", secretCommand},
		{"cat > dump.py <<'EOF'\nopen('.env').read()\nEOF\npython3 dump.py", sensitiveFile},
		{"cat > dump.py <<'EOF'\nprint(1)\nEOF\npython3 dump.py", ""},
		{"cat > run.sh <<'EOF'\nenv\nEOF\ncat run.sh | head", ""},
		{"cat > run.sh <<'EOF'\nenv\nEOF\ngrep env < run.sh", ""},
	}
}

// printedScriptCommands: what echo and printf print is the script of the
// shell they feed.
func printedScriptCommands() []commandCase {
	return []commandCase{
		{"printf 'env\\n' | bash", secretCommand},
		{"printf '%s\\n' env | bash", secretCommand},
		{"echo -n env | bash", secretCommand},
		{"echo -e 'env' | bash", secretCommand},
		{"echo 'echo hi\\nenv' | bash", secretCommand},
		{"printf 'sed -i s/a/b/ .env\\n' | sh", sensitiveFile},
		{"echo -n hi | bash", ""},
		{"printf '%s\\n' hi | bash", ""},
	}
}

// feedThroughCommands: a program that is not known to consume its input
// passes the script on to the shell that ends the pipe.
func feedThroughCommands() []commandCase {
	return []commandCase{
		{"cat <<'EOF' | grep -v '^#' | bash\nenv\nEOF", secretCommand},
		{"cat <<'EOF' | envsubst | bash\nenv\nEOF", secretCommand},
		{"cat <<'EOF' | tac | bash\nenv\nEOF", secretCommand},
		{"cat <<'EOF' | perl -pe 1 | bash\nenv\nEOF", secretCommand},
		{"cat <<'EOF' | wc -l | cat\nenv\nEOF", ""},
		{"cat <<'EOF' | sha256sum | cat\nenv\nEOF", ""},
	}
}

// commandFlagCommands: programs that take a command line through a flag.
func commandFlagCommands() []commandCase {
	return []commandCase{
		{"flock /tmp/f -c 'env'", secretCommand},
		{"flock /tmp/f --command env", secretCommand},
		{"nix-shell --run 'env'", secretCommand},
		{"doppler run --command 'env'", secretCommand},
		{"infisical run --command env", secretCommand},
		{"npx -c 'env'", secretCommand},
		{"nix develop -c printenv DB_PASSWORD", secretCommand},
		{"su --command=env", secretCommand},
		{"su --command env", secretCommand},
		{"su -c env", secretCommand},
		{"runuser -u app -c env", secretCommand},
		{"flock /tmp/f -c 'echo hi'", ""},
		{"nix-shell --run 'echo hi'", ""},
		{"doppler run --command 'echo hi'", ""},
	}
}

// liveExpansionCommands: an expansion in a double-quoted script is live in
// the outer shell, whatever quotes the script puts around it.
func liveExpansionCommands() []commandCase {
	return []commandCase{
		{"t=$(gh auth token); bash -c \"echo '$t'\"", secretCommand},
		{"ssh host \"echo '$GH_TOKEN'\"", secretCommand},
		{"eval \"echo '$GH_TOKEN'\"", secretCommand},
		{"bash -c \"echo '\\$GH_TOKEN'\"", ""},
		{"bash -c 'echo '\"'\"'$GH_TOKEN'\"'\"''", ""},
		{"eval 'echo '\"'\"'$GH_TOKEN'\"'\"''", ""},
	}
}

// launcherCommands: programs that were not checked before, and the shell
// forms that read a here-document.
func launcherCommands() []commandCase {
	manyFlags := "docker run --rm" + strings.Repeat(" -e A=1", 20) + " img env"

	return []commandCase{
		{manyFlags, secretCommand},
		{`find . -exec env \;`, secretCommand},
		{`find . -execdir printenv \;`, secretCommand},
		{`find . -ok env \;`, secretCommand},
		{`find . -exec cat {} +`, ""},
		{`find . -exec ls \; -exec env \;`, secretCommand},
		{"nsenter -t 1 -m env", secretCommand},
		{"chroot /r env", secretCommand},
		{"script -qc env /dev/null", secretCommand},
		{"sg docker env", secretCommand},
		{"nsenter -t 1 -m sh <<'EOF'\nenv\nEOF", secretCommand},
		{"chroot /r sh <<'EOF'\nenv\nEOF", secretCommand},
		{"eval \"$(cat <<'EOF'\nenv\nEOF\n)\"", secretCommand},
		{"bash -c \"$(cat <<'EOF'\nenv\nEOF\n)\"", secretCommand},
		{"eval \"$(cat <<'EOF'\necho hi\nEOF\n)\"", ""},
		{"nsenter -t 1 -m ls", ""},
		{"chroot /r ls", ""},
	}
}

// shellAndWrapperCommands: more shells and wrappers.
func shellAndWrapperCommands() []commandCase {
	return []commandCase{
		{"fish -c env", secretCommand},
		{"ash -c env", secretCommand},
		{"mksh -c env", secretCommand},
		{"busybox sh -c env", secretCommand},
		{"busybox sh <<'EOF'\nenv\nEOF", secretCommand},
		{"fish <<'EOF'\nenv\nEOF", secretCommand},
		{"caffeinate env", secretCommand},
		{"caffeinate -t 5 env", secretCommand},
		{"chrt -f 10 env", secretCommand},
		{"taskset 0x3 env", secretCommand},
		{"taskset -c 0 env", secretCommand},
		{"unbuffer env", secretCommand},
		{"ionice -c 2 env", secretCommand},
		{"sudo --user root env", secretCommand},
		{"timeout --signal KILL 5 env", secretCommand},
		{"/usr/bin/time -o out env", secretCommand},
		{"sudo --login <<'EOF'\nenv\nEOF", secretCommand},
		{"sudo --shell <<'EOF'\nenv\nEOF", secretCommand},
		{"ssh -- host env", secretCommand},
		{"ssh -B addr host env", secretCommand},
		{"sudo --user root ls", ""},
		{"timeout --signal KILL 5 ls", ""},
		{"chrt -f 10 ls", ""},
	}
}
