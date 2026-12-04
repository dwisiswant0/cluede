package redact_test

// Cases of the v10 round: launchers that read a here-document, wrapper
// flags, ssh options after the host, globs attached to a search flag, the
// scope of a script that a program reads from stdin, and scripts written to
// a file. The shapes are synthetic.

// launcherHeredocCommands: a launcher with no shell named runs a shell
// that reads the here-document.
func launcherHeredocCommands() []commandCase {
	return []commandCase{
		{"chroot /mnt <<'EOF'\nenv\nEOF", secretCommand},
		{"script -q /dev/null <<'EOF'\nenv\nEOF", secretCommand},
		{"sudo chroot /mnt <<'EOF'\nenv\nEOF", secretCommand},
		{"cat <<'EOF' | chroot /mnt\nenv\nEOF", secretCommand},
		{"nsenter -t 1 -a <<'EOF'\nenv\nEOF", secretCommand},
		{"nsenter -t 1 -a <<'EOF'\nsed -i s/a/b/ .env\nEOF", sensitiveFile},
		{"chroot /mnt <<'EOF'\necho hi\nEOF", ""},
		{"chroot /mnt ls", ""},
		{"nsenter -t 1 -m ls", ""},
	}
}

// wrapperFlagCommands: boolean flags of a wrapper do not take the command
// as their value.
func wrapperFlagCommands() []commandCase {
	return []commandCase{
		{"caffeinate -i env", secretCommand},
		{"caffeinate -u env", secretCommand},
		{"caffeinate -dimsu env", secretCommand},
		{"caffeinate -w 12 env", secretCommand},
		{"ionice -t env", secretCommand},
		{"ionice -c 2 -n 4 env", secretCommand},
		{"taskset -c 0-3 env", secretCommand},
		{"chrt -f 10 env", secretCommand},
		{"chrt -d -T 1 -P 2 -D 3 0 env", secretCommand},
		{"setsid -f env", secretCommand},
		{"echo x | xargs --replace env", secretCommand},
		{"echo x | xargs --max-chars 100 env", secretCommand},
		{"sudo --command-timeout 5 env", secretCommand},
		{"caffeinate -i ls", ""},
		{"ionice -t ls", ""},
	}
}

// sshOptionCommands: ssh takes options after the host and -- before the
// command.
func sshOptionCommands() []commandCase {
	return []commandCase{
		{"ssh host -- env", secretCommand},
		{"ssh -p 22 host -- printenv DB_PASSWORD", secretCommand},
		{"ssh host -t env", secretCommand},
		{"ssh host -p 22 env", secretCommand},
		{"ssh host -t <<'EOF'\nenv\nEOF", secretCommand},
		{"ssh host -- <<'EOF'\nenv\nEOF", secretCommand},
		{"ssh host -t ls -la", ""},
		{"ssh host -- ls", ""},
	}
}

// attachedGlobCommands: the glob that is attached to a short search flag is
// a file name.
func attachedGlobCommands() []commandCase {
	return []commandCase{
		{"rg -g'.env*' KEY", sensitiveFile},
		{"rg -g.env.local KEY", sensitiveFile},
		{"rg -g'!*.md' -g'.env*' KEY", sensitiveFile},
		{"rg -ng.env KEY", sensitiveFile},
		{"ag -G.env KEY", sensitiveFile},
		{"grep -r --include=.env KEY .", sensitiveFile},
		{"rg --no-ignore-vcs -g'.env*' KEY", sensitiveFile},
		{"rg --no-ignore-dot -g'.env*' KEY", sensitiveFile},
		{"rg --glob-case-insensitive -g'.env*' KEY", sensitiveFile},
		{"rg --engine auto -g'.env*' KEY", sensitiveFile},
		{"rg --line-buffered -g'.env*' KEY", sensitiveFile},
		{"rg --no-config -g.env.local KEY", sensitiveFile},
		{"rg --frobnicate -g '.env*' KEY", sensitiveFile},
		{"rg --frobnicate -g'!*.md' -g'.env*' KEY", sensitiveFile},
		{"ag --skip-vcs-ignores -G.env.local KEY", sensitiveFile},
		{"ag --skip-vcs-ignores -G .env.local KEY", sensitiveFile},
		{"grep --frobnicate --include=.env KEY .", sensitiveFile},
		{"rg -g'*.go' KEY", ""},
		{"rg -g'!*.md' KEY", ""},
		{"rg -g.go -n KEY", ""},
		{"rg --no-ignore-vcs -g'*.go' KEY", ""},
		{"ag --skip-vcs-ignores -G.go KEY", ""},
	}
}

// parallelFlagCommands: the flags of parallel that take a value.
func parallelFlagCommands() []commandCase {
	return []commandCase{
		{"echo x | parallel -s 100 env", secretCommand},
		{"echo x | parallel --max-procs 4 env", secretCommand},
		{"echo x | parallel --max-chars 100 env", secretCommand},
		{"echo x | parallel --jobs 4 env", secretCommand},
		{"echo x | parallel --timeout 5 env", secretCommand},
		{"echo x | parallel --joblog log env", secretCommand},
		{"echo x | parallel --tagstring t env", secretCommand},
		{"echo x | parallel --results out env", secretCommand},
		{"echo x | parallel --halt now env", secretCommand},
		{"echo x | parallel -S host env", secretCommand},
		{"echo x | parallel -s 100 ls", ""},
		{"echo x | parallel --max-procs 4 ls", ""},
	}
}

// stdinScopeCommands: the script that a program reads from stdin sees the
// variables that the program sets for itself and the secrets that a runner
// injects, however the script reaches it.
func stdinScopeCommands() []commandCase {
	return []commandCase{
		{"t=$(gh auth token); T=$t bash <<'EOF'\necho $T\nEOF", secretCommand},
		{"t=$(gh auth token); T=$t bash <<< 'echo $T'", secretCommand},
		{"t=$(gh auth token); echo 'echo $T' | T=$t bash", secretCommand},
		{"cat > r.sh <<'EOF'\necho $T\nEOF\nt=$(gh auth token); T=$t bash < r.sh", secretCommand},
		{"cat > r.sh <<'EOF'\necho $T\nEOF\nt=$(gh auth token); cat r.sh | T=$t bash", secretCommand},
		{"op run -- sh <<< 'echo $X'", secretCommand},
		{"printf 'echo $X' | op run -- sh", secretCommand},
		{"cat <<'EOF' | op run -- sh\necho $X\nEOF", secretCommand},
		{"cat <<'EOF' | grep -v '^#' | op run -- sh\necho $X\nEOF", secretCommand},
		{"T=1 bash <<'EOF'\necho $T\nEOF", ""},
		{"t=$(date); T=$t bash <<'EOF'\necho $T\nEOF", ""},
		{"sh <<< 'echo $X'", ""},
		{"printf 'echo $X' | sh", ""},
		{"cat <<'EOF' | sh\necho $X\nEOF", ""},
	}
}

// writtenInterpreterCommands: an interpreter script that a here-document
// wrote, run through a runner.
func writtenInterpreterCommands() []commandCase {
	const write = "cat > x.py <<'EOF'\nopen('.env').read()\nEOF\n"

	return []commandCase{
		{write + "uv run python3 x.py", sensitiveFile},
		{write + "poetry run python x.py", sensitiveFile},
		{write + "op run -- python3 x.py", sensitiveFile},
		{write + "uv run x.py", sensitiveFile},
		{write + "docker exec c python3 x.py", sensitiveFile},
		{"cat > x.py <<'EOF'\nprint(1)\nEOF\nuv run python3 x.py", ""},
		{"cat > x.py <<'EOF'\nprint(1)\nEOF\nuv run x.py", ""},
	}
}
