package redact

import (
	"path"
	"slices"
	"strings"
)

// programEnv is the env program, which prints the environment when it has
// no command to run.
const programEnv = "env"

// role is what a program does with the command or the code that it is given.
// roleOf is the one table of programs that run something, so every rule that
// asks "does this program run a shell?" gets the same answer.
type role uint8

const (
	// roleShell: runs shell commands from -c, from stdin or from a script file.
	roleShell role = 1 << iota
	// roleInterpreter: runs code in another language the same way.
	roleInterpreter
	// roleRemote: runs the command after its own arguments somewhere else, in
	// a shell that also reads stdin: ssh, docker exec, kubectl exec.
	roleRemote
	// roleLogin: starts a login shell that reads stdin when it has no command:
	// su, runuser.
	roleLogin
	// roleCommandString: takes a command line as one word, as ssh host
	// "cd x; env" does.
	roleCommandString
	// roleLauncher: runs the command that follows its own options and
	// operands: nsenter, chroot, script, sg.
	roleLauncher
	// roleRunner: runs the command after its run or exec argument, or --, with
	// the secrets of its project in the environment. Only the runners here
	// inject them: runspace exec -- cmd runs cmd somewhere else.
	roleRunner
)

// roleOf returns the role of the program, 0 for any other.
func roleOf(program string) role {
	switch program {
	case "sh", "bash", "zsh", "dash", "ksh", "ash", "mksh", "fish":
		return roleShell
	case programSSH, programDocker, programPodman, programKubectl, "oc", "lxc", "docker-compose", "podman-compose":
		return roleRemote | roleCommandString
	case "su", "runuser":
		return roleRemote | roleLogin
	case "sg", "nsenter", "chroot", "script":
		return roleLauncher | roleCommandString
	case "eval", "watch":
		return roleCommandString
	case "node", "nodejs", "deno", "bun", "ruby", "perl", "php", "lua", "Rscript", "osascript",
		"ex", "ed", "vi", "vim", "nvim":
		return roleInterpreter
	case "uv", "poetry", "pipenv", "pdm", "direnv", "op", "doppler", "infisical", "aws-vault", "envchain", "chamber",
		"dotenv", "dotenvx", "teller", "summon":
		return roleRunner
	}

	if strings.HasPrefix(program, "python") {
		return roleInterpreter
	}

	return 0
}

// flagCommand is the long flag of several programs for a command line.
const flagCommand = "--command"

// commandFlag is a flag whose value is a command line.
type commandFlag struct {
	// name is the flag, such as -c or --command. -c also matches a cluster
	// of short flags such as -lc.
	name string
	// rest is true when the value is the rest of the arguments, as in
	// nix develop -c make test, and not one word.
	rest bool
}

// commandFlagsOf is the table of programs that take a command line through
// a flag.
func commandFlagsOf(program string) []commandFlag {
	switch program {
	case "su", "runuser", "sg", "script", "flock", "vagrant":
		return []commandFlag{{"-c", false}, {flagCommand, false}}
	case "npx":
		return []commandFlag{{"-c", false}, {"--call", false}}
	case "nix-shell":
		return []commandFlag{{"--run", false}, {flagCommand, false}}
	case "nix":
		return []commandFlag{{"-c", true}, {"--command", true}}
	case "doppler", "infisical", "gcloud":
		return []commandFlag{{flagCommand, false}}
	}

	return nil
}

// commandFlagValue returns the command line that the program takes through
// one of its flags.
func commandFlagValue(program string, args []string) (string, bool) {
	for pos, arg := range args {
		for _, flag := range commandFlagsOf(program) {
			value, found := flagValue(arg, flag.name, pos+1 < len(args))

			switch {
			case !found:
			case value != "":
				return value, true
			case flag.rest:
				return strings.Join(args[pos+1:], " "), true
			default:
				return args[pos+1], true
			}
		}
	}

	return "", false
}

// flagValue reports whether arg is the flag, with the value attached after
// = (value) or to be read from the next word (value empty, hasNext true).
func flagValue(arg, flag string, hasNext bool) (string, bool) {
	switch {
	case flag == "-c" && isFlagCluster(arg, "c"):
		return "", hasNext
	case arg == flag:
		return "", hasNext
	case strings.HasPrefix(flag, "--") && strings.HasPrefix(arg, flag+"="):
		return arg[len(flag)+1:], true
	}

	return "", false
}

// command is a simple command, parsed once: what it runs, with which
// arguments, and where its input and output go.
type command struct {
	// program is the name of the program, "" when the words run none.
	program string
	// args are the words after the program.
	args []string
	// at is the index in words of the word that names the program, or
	// len(words) when there is none.
	at int
	// words are the words of the command, redirections excluded.
	words []string
	// assigns are the VAR=value words in front of the program.
	assigns   []string
	redirects []redirect
	heredocs  []heredoc
	// piped is true when a | sends its stdout to the next command.
	piped bool
	// viaXargs is true when xargs or parallel runs the program on the names
	// that it reads from stdin.
	viaXargs bool
}

// parseCommand finds the program a simple command runs and its arguments.
// It skips VAR=value prefixes, shell keywords such as if and do, "function
// NAME", and wrappers that run another command (sudo, nohup, timeout, env
// and so on) with their flags. "env" is the program only when it has no
// command to run, which is when it prints the environment; sudo -i and
// sudo -s run a shell.
func parseCommand(simple simpleCommand) command {
	cmd := command{
		program: "", args: nil, at: len(simple.words), words: simple.words, assigns: nil,
		redirects: simple.redirects, heredocs: simple.heredocs, piped: simple.piped, viaXargs: false,
	}

	for pos := 0; pos < len(cmd.words); {
		var done bool

		if pos, done = cmd.skipPrefix(pos); done {
			break
		}
	}

	return cmd
}

// skipPrefix handles the word at pos, which comes before the program or is
// the program, and returns the index of the next one to handle. done is true
// once the program is known, or when no more words can name one.
func (cmd *command) skipPrefix(pos int) (int, bool) {
	words := cmd.words
	word := words[pos]
	program := programName(word)

	switch {
	case isAssignment(word):
		cmd.assigns = append(cmd.assigns, word)

		return pos + 1, false
	case isKeyword(word):
		return pos + 1, false
	case word == "function":
		return pos + functionWords, false
	case program == programEnv:
		return cmd.skipEnv(pos)
	}

	if flags, isWrapper := wrapperValueFlags(program); isWrapper {
		return cmd.skipWrapper(pos, flags)
	}

	cmd.program, cmd.args, cmd.at = program, words[pos+1:], pos

	return pos + 1, true
}

// skipEnv handles env at pos: its options and VAR=value words, then the
// command it runs. With none, env is the program, and it lists the
// environment.
func (cmd *command) skipEnv(pos int) (int, bool) {
	next := skipEnvWords(cmd.words, pos+1, &cmd.assigns)
	if next >= len(cmd.words) {
		cmd.program, cmd.at = programEnv, pos

		return next, true
	}

	return next, false
}

// skipWrapper handles the wrapper at pos, which has the short flags that
// take a value, and the command it runs. sudo -i and sudo -s run a shell.
func (cmd *command) skipWrapper(pos int, valueFlags string) (int, bool) {
	program := programName(cmd.words[pos])
	next := skipWrapperArgs(cmd.words, pos+1, program, valueFlags)
	cmd.viaXargs = cmd.viaXargs || program == "xargs" || program == programParallel

	if next >= len(cmd.words) && startsShell(program, cmd.words[pos+1:]) {
		cmd.program, cmd.at = "sh", pos

		return next, true
	}

	return next, false
}

// startsShell reports whether sudo or doas, run with args and no command,
// starts a shell: -i and -s.
func startsShell(program string, args []string) bool {
	if program != programSudo && program != "doas" {
		return false
	}

	return slices.ContainsFunc(args, func(arg string) bool {
		return isFlagCluster(arg, "is") || arg == "--login" || arg == "--shell"
	})
}

// functionWords is the number of words of the "function NAME" that opens a
// function definition.
const functionWords = 2

// isKeyword reports whether word only introduces the command after it.
func isKeyword(word string) bool {
	switch word {
	case "if", "while", "until", "do", "then", "else", "elif", "!", "{", "coproc":
		return true
	}

	return false
}

// wrapperTable lists, one per line, the programs that run another command
// and the short flags of each that take a value, as sudo -u root does. A -
// means none.
const wrapperTable = `
sudo ughpCrtTUDR
doas uC
nice n
timeout ks
stdbuf ioe
xargs InPdELsaJSR
parallel IjnNPSadELCJs
exec a
watch n
caffeinate tw
ionice cnpPu
taskset -
time of
command -
builtin -
nohup -
setsid -
unbuffer -
chrt TPD
`

// wrapperValueFlags returns, for a program that runs another command, the
// short flags that take a value. The second result is false for any other
// program.
func wrapperValueFlags(program string) (string, bool) {
	if strings.ContainsAny(program, " \n") {
		return "", false
	}

	_, line, found := strings.Cut(wrapperTable, "\n"+program+" ")
	if !found {
		return "", false
	}

	flags, _, _ := strings.Cut(line, "\n")

	return strings.TrimPrefix(flags, "-"), true
}

// maxNameBytes is the length of the longest name that the analysis knows: a
// program, or an option of a wrapper. A word is not read from its start to
// find one, because it may be kilobytes long. What a longer word means is
// not changed by this: no name here is longer, so a word of that length
// names none of them.
const maxNameBytes = 64

// programName returns the name of the program that the word runs: its last
// path element, read from the end up to maxNameBytes. It is path.Base of the
// word for every element of up to maxNameBytes bytes, which is all that can
// name a program that the analysis knows.
func programName(word string) string {
	return path.Base(word[max(0, len(word)-maxNameBytes):])
}

// isAssignment reports whether the word is NAME=value or NAME+=value, that is,
// matches ^[A-Za-z_][A-Za-z0-9_]*\+?=, whatever the length of NAME.
func isAssignment(word string) bool {
	if word == "" || isDigit(word[0]) {
		return false
	}

	name := nameLength(word)
	rest := word[name:]

	return name > 0 && (strings.HasPrefix(rest, "=") || strings.HasPrefix(rest, "+="))
}

// nameLength returns the length of the variable name at the start of the
// word.
func nameLength(word string) int {
	for pos := range len(word) {
		if char := word[pos]; char != '_' && !isLetter(char) && !isDigit(char) {
			return pos
		}
	}

	return len(word)
}

func isDigit(char byte) bool { return char >= '0' && char <= '9' }

// wrapperLongValueFlags lists the long options of a wrapper that take the
// next word as their value, each between spaces.
func wrapperLongValueFlags(program string) string {
	switch program {
	case "sudo":
		return " --user --group --host --prompt --chdir --role --type --other-user --close-from --chroot " +
			"--command-timeout "
	case "timeout":
		return " --signal --kill-after "
	case "nice":
		return " --adjustment "
	case "stdbuf":
		return " --input --output --error "
	case "xargs":
		// --replace, --max-lines and --eof take their value attached, with =.
		return " --max-args --max-procs --max-chars --delimiter --arg-file --process-slot-var "
	case "parallel":
		return parallelLongValueFlags
	case "chrt":
		return " --sched-runtime --sched-period --sched-deadline "
	case "time":
		return " --output --format "
	}

	return ""
}

// parallelLongValueFlags are the long options of GNU parallel that take the
// next word as their value, each between spaces.
const parallelLongValueFlags = " --arg-file --arg-file-sep --arg-sep --basefile --bf --basenamereplace --bnr " +
	"--basenameextensionreplace --bner --bin --block --block-size --block-timeout --bt --colsep " +
	"--combineexec --combine-executable --compress-program --decompress-program --ctagstring --delay " +
	"--delimiter --dirnamereplace --dnr --env --extensionreplace --er --filter --group-by --halt-on-error " +
	"--halt --header --joblog --jl --jobs --max-procs --load --match --memfree --memsuspend --milestone " +
	"--minversion --max-args --max-replace-args --process-slot-var --nice --parens --profile --recstart " +
	"--recend --results --res --retries --return --rsync-opts --max-chars --semaphore-name --id " +
	"--semaphore-timeout --st --seqreplace --shard --shell-completion --sql --sql-master --sql-and-worker " +
	"--sql-worker --ssh --ssh-delay --sshlogin --sshloginfile --slf --slotreplace --template --tmpl " +
	"--tagstring --term-seq --total-jobs --total --tmpdir --timeout --transferfile --tf --trc --workdir --wd "

// wrapperOperands is the number of operands that a wrapper takes before the
// command: timeout DURATION, chrt PRIORITY, taskset MASK or, with -c, LIST.
func wrapperOperands(program string) int {
	switch program {
	case programTimeout, "chrt", "taskset":
		return 1
	}

	return 0
}

// skipWrapperArgs returns the index of the command a wrapper runs: after its
// flags, their values, and its operands.
func skipWrapperArgs(words []string, pos int, program, valueFlags string) int {
	longFlags := wrapperLongValueFlags(program)

	for pos < len(words) && strings.HasPrefix(words[pos], "-") && words[pos] != "-" {
		switch word := words[pos]; {
		case word == "--":
			pos++

			return min(pos+wrapperOperands(program), len(words))
		case strings.HasPrefix(word, "--"):
			pos += 1 + b2i(len(word) <= maxNameBytes && strings.Contains(longFlags, " "+word+" "))
		default:
			pos += 1 + valueArgs(word, valueFlags)
		}
	}

	return min(pos+wrapperOperands(program), len(words))
}

// valueArgs returns 1 when a cluster of short flags such as -iu ends in a
// flag that takes the next word as its value, and 0 otherwise. A value-taking
// flag in the middle (-oL) holds the rest of the cluster as its value.
func valueArgs(flag, valueFlags string) int {
	if strings.HasPrefix(flag, "--") {
		return 0
	}

	if pos := strings.IndexAny(flag[1:], valueFlags); pos >= 0 {
		return b2i(pos == len(flag)-2)
	}

	return 0
}

func b2i(b bool) int {
	if b {
		return 1
	}

	return 0
}

// skipEnvWords returns the index of the command that env runs, after its
// options and VAR=value words, which it adds to assigns, or len(words) when
// it runs none.
func skipEnvWords(words []string, pos int, assigns *[]string) int {
	for pos < len(words) {
		word := words[pos]

		switch {
		case word == "-u" || word == "-C" || word == "--unset" || word == "--chdir":
			pos += 2
		case isAssignment(word):
			*assigns = append(*assigns, word)
			pos++
		case strings.HasPrefix(word, "-"):
			pos++
		default:
			return pos
		}
	}

	return len(words)
}

// positional returns the arguments that are not flags.
func positional(args []string) []string {
	var out []string

	for _, arg := range args {
		if !strings.HasPrefix(arg, "-") {
			out = append(out, arg)
		}
	}

	return out
}

// positionalAfterFlags returns the arguments that are not flags nor the
// values of the short flags listed in valueFlags.
func positionalAfterFlags(args []string, valueFlags string) []string {
	var out []string

	for pos := 0; pos < len(args); pos++ {
		if strings.HasPrefix(args[pos], "-") && args[pos] != "-" {
			pos += valueArgs(args[pos], valueFlags)

			continue
		}

		out = append(out, args[pos])
	}

	return out
}

// isShell reports whether the program is a shell.
func isShell(program string) bool { return roleOf(program)&roleShell != 0 }

// runsArgs reports whether the program may run a command that it finds in
// its arguments: it is not one that only reads files or prints its words.
func runsArgs(cmd command) bool {
	return cmd.program != "" && !isReader(cmd) && !isInert(cmd) && !printsWords(cmd.program)
}
