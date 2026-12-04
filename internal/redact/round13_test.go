package redact_test

// Cases of the v13 round: command lines that a program joins before the
// remote shell runs them. The shapes are synthetic.

// joinedRemoteCommands: ssh, and a program that is not known with a command
// after --, join their words into one line, so a word with a blank can be
// the start of a command whose arguments are the words after it.
func joinedRemoteCommands() []commandCase {
	return []commandCase{
		{"ssh host 'cd /app &&' env", secretCommand},
		{"ssh host 'cd /app;' printenv", secretCommand},
		{"ssh host 'export A=1;' env", secretCommand},
		{"ssh host sudo 'gh auth' token", secretCommand},
		{"ssh host 'cd /app &&' gh auth token", secretCommand},
		{"op run -- ssh host 'cd /app &&' env", secretCommand},
		{"docker exec c ssh host 'cd /app &&' env", secretCommand},
		{"gcloud compute ssh vm -- sudo 'bash -s' <<'EOF'\nenv\nEOF", secretCommand},
		{"gcloud compute ssh vm -- 'cd /app &&' env", secretCommand},
		{"gcloud compute ssh vm -- 'gh auth' token", secretCommand},
		{"ssh host 'cd /app &&' ls", ""},
		{"ssh host 'cd /app;' printenv HOME", ""},
		{"ssh host sudo 'gh auth' status", ""},
		{"gcloud compute ssh vm -- sudo 'echo hi' <<'EOF'\nenv\nEOF", ""},
		// kubectl runs its argv after -- without a shell: a blank in a word does
		// not start a command.
		{"kubectl exec pod -- sudo 'bash -s' <<'EOF'\nenv\nEOF", ""},
	}
}

// sshFlagCommands: programs that take the command line of an ssh session
// through a flag.
func sshFlagCommands() []commandCase {
	return []commandCase{
		{"vagrant ssh -c env", secretCommand},
		{"vagrant ssh --command env", secretCommand},
		{"vagrant ssh --command=env", secretCommand},
		{"vagrant ssh -c 'cd /app; printenv'", secretCommand},
		{"gcloud compute ssh vm --command env", secretCommand},
		{"gcloud compute ssh vm --command=printenv", secretCommand},
		{"vagrant ssh -c ls", ""},
		{"gcloud compute ssh vm --command ls", ""},
	}
}
