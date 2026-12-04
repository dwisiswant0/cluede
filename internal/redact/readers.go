package redact

import (
	"slices"
	"strings"
)

// readerPrograms is the one table of programs that only read the files they
// are given. A Bash call that names a sensitive path keeps its text only if
// every program that names it is here (see isReader): any other program
// might write the secret into the file, as in sed -i s/x/PASS=y/ .env, and
// the call text would then carry it.
//
// A program is here only if no flag or operand makes it write to a file it
// is given. The ones that have such a flag are listed in isReader with the
// condition under which they stop being readers: xxd (a second file is its
// output), less -o and -O, tree -o, git --output, and the hooks that run a
// program: git -c core.pager, git grep -O, rg --pre, LESSOPEN. Add a program
// only after reading its manual for an output flag or a hook, and put it
// there.
//
// cp, mv, install and dd are here for their sources: writesSensitivePath
// checks their destination.
//
// The rule fails closed, so it also replaces calls that carry no secret:
// chmod 600 .env, source .env, rm .env, git commit -m "stop reading .env",
// and a loop over a list of env files.
const readerPrograms = " cat bat batcat less more head tail tac nl grep egrep fgrep rg ag zgrep zcat wc ls stat file " +
	"diff cmp md5sum shasum sha1sum sha256sum sha512sum b3sum realpath readlink dirname basename test [ [[ " +
	"du tree xxd od hexdump strings jq cp mv install dd "

// gitReaders are the git subcommands that read or stage a file without
// changing its content.
const gitReaders = " diff status log show add rm check-ignore blame ls-files grep rev-parse "

// findWriters are the find actions that run a command or write a file.
const findWriters = " -exec -execdir -ok -okdir -delete -fprint -fprint0 -fprintf -fls "

// xxdValueFlags are the xxd options that take the next word as their value.
const xxdValueFlags = " -c -g -l -o -s -R "

// isReader reports whether the command only reads files. A hook that the
// command is told to run, such as git -c core.pager=CMD, rg --pre CMD or
// LESSOPEN, turns any reader into a program that may write them.
func isReader(cmd command) bool {
	if slices.ContainsFunc(cmd.assigns, runsPagerHook) {
		return false
	}

	switch cmd.program {
	case "git":
		return gitReads(cmd.args)
	case "rg":
		if hasFlag(cmd.args, "--pre") {
			return false
		}
	case programFind:
		return !slices.ContainsFunc(cmd.args, func(arg string) bool { return strings.Contains(findWriters, " "+arg+" ") })
	case "xxd", "less", "tree":
		return !writesNamedFile(cmd.program, cmd.args)
	}

	return cmd.program != "" && strings.Contains(readerPrograms, " "+cmd.program+" ")
}

// runsPagerHook reports whether the VAR=value word sets a variable that
// names a command for less to run on each file it opens.
func runsPagerHook(assign string) bool {
	return strings.HasPrefix(assign, "LESSOPEN=") || strings.HasPrefix(assign, "LESSCLOSE=")
}

// gitReads reports whether git, run with args, only reads: the subcommand is
// one that does, no config override can name a program to run, and no flag
// names an output file or a program to open files in.
func gitReads(args []string) bool {
	sub, overridden := gitSubcommand(args)
	if overridden || !strings.Contains(gitReaders, " "+sub+" ") || hasFlag(args, "--output") {
		return false
	}

	return sub != "grep" || !slices.ContainsFunc(args, func(arg string) bool {
		return strings.HasPrefix(arg, "-O") || hasFlag([]string{arg}, "--open-files-in-pager")
	})
}

// maxXXDFiles is the most that xxd reads, without writing its second file.
const maxXXDFiles = 1

// writesNamedFile reports whether xxd, less or tree, run with args, write
// to a file that an operand or a flag names.
func writesNamedFile(program string, args []string) bool {
	switch program {
	case "xxd":
		return xxdFiles(args) > maxXXDFiles // xxd [infile [outfile]], also with -r
	case "less":
		return hasFlag(args, "--log-file") || hasFlag(args, "--LOG-FILE") ||
			slices.ContainsFunc(args, func(arg string) bool { return isFlagCluster(arg, "oO") })
	}

	return slices.ContainsFunc(args, func(arg string) bool { return isFlagCluster(arg, "o") })
}

// hasFlag reports whether args hold the long flag, alone or as flag=value.
func hasFlag(args []string, flag string) bool {
	return slices.ContainsFunc(args, func(arg string) bool { return arg == flag || strings.HasPrefix(arg, flag+"=") })
}

// xxdFiles counts the file operands of xxd: its input and its output.
func xxdFiles(args []string) int {
	files := 0

	for pos := 0; pos < len(args); pos++ {
		switch {
		case strings.Contains(xxdValueFlags, " "+args[pos]+" "):
			pos++
		case args[pos] == "-" || !strings.HasPrefix(args[pos], "-"):
			files++ // - is stdin or stdout
		}
	}

	return files
}

// gitSubcommand returns the first argument of git that is not an option or
// the value of -C or -c, or "" when there is none. The second result is true
// when -c or --config-env overrides a setting, which can name a program to
// run.
func gitSubcommand(args []string) (string, bool) {
	overridden := false

	for pos := 0; pos < len(args); pos++ {
		switch {
		case args[pos] == "-C":
			pos++
		case args[pos] == "-c" || strings.HasPrefix(args[pos], "--config-env"):
			overridden = true
			pos++
		case !strings.HasPrefix(args[pos], "-"):
			return args[pos], overridden
		}
	}

	return "", overridden
}

// isFlagCluster reports whether arg is a short flag cluster such as -sv
// that holds one of the letters.
func isFlagCluster(arg, letters string) bool {
	return strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "--") && strings.ContainsAny(arg, letters)
}
