package redact

import (
	"path"
	"regexp"
	"slices"
	"strings"
)

// dumperSubcommands lists, one per line, programs whose subcommands print a
// credential: the program, then the non-flag arguments to look for. A *
// matches any characters.
const dumperSubcommands = `
gh auth token
aws configure get
aws configure export-credentials
gcloud auth print-*token
gcloud auth * print-*token
kubectl get secret*
security find-*-password
op read
vault kv get
vault read
pass show
`

// Programs that other tables name too.
const (
	programSSH      = "ssh"
	programDocker   = "docker"
	programKubectl  = "kubectl"
	programPodman   = "podman"
	programPrintenv = "printenv"
	programTee      = "tee"
	programSet      = "set"
	programCat      = "cat"
	programEcho     = "echo"
	programPrintf   = "printf"
	programSudo     = "sudo"
	programTimeout  = "timeout"
	programParallel = "parallel"
	programDeclare  = "declare"
	programTypeset  = "typeset"
	programFind     = "find"
)

// varReference finds $NAME and ${NAME} in a word, whatever the case. Group 2
// is set for ${NAME:+word} and ${NAME+word}, which expand to word, not to the
// value.
var varReference = regexp.MustCompile(`\$\{?([A-Za-z_][A-Za-z0-9_]*)(:?\+)?`)

// printedVariables returns the names of the variables whose values word
// expands to.
func printedVariables(word string) []string {
	var names []string

	for _, ref := range varReference.FindAllStringSubmatch(strings.ReplaceAll(word, markedDollar, ""), -1) {
		if ref[2] == "" || !strings.HasPrefix(ref[0], "${") {
			names = append(names, ref[1])
		}
	}

	return names
}

// runsSecretDumper reports whether a simple command, given as its program
// and arguments, prints credentials. isSecret says whether a variable holds
// a dumper's output. injected is true when a runner such as op run puts the
// secrets of a project into the environment of the command, so printenv
// prints one whatever its name. Reading the arguments of the programs that
// look at them is charged to state: a command line is asked about once for
// each word that may start it.
func runsSecretDumper(
	program string, args []string, isSecret func(string) bool, injected bool, state *analysisState,
) bool {
	if readsArguments(program) && !state.charge(wordBytes(args)) {
		return true
	}

	return runsBuiltinDumper(program, args, isSecret, injected) ||
		showsToken(program, args) ||
		runsDumperSubcommand(program, args)
}

// readsArguments reports whether runsSecretDumper looks into the arguments
// of the program, which costs time in proportion to their size.
func readsArguments(program string) bool {
	switch program {
	case programPrintenv, programDeclare, programTypeset, programEcho, programPrintf:
		return true
	}

	return len(dumperPatterns(program)) > 0
}

// wordBytes returns the size of the words, with a blank after each.
func wordBytes(words []string) int {
	size := 0
	for _, word := range words {
		size += len(word) + 1
	}

	return size
}

// runsBuiltinDumper covers the commands that list the environment or read
// a variable that holds a secret.
func runsBuiltinDumper(program string, args []string, isSecret func(string) bool, injected bool) bool {
	switch program {
	case programEnv:
		return true // parseCommand returns env only when it runs no command
	case programPrintenv:
		return injected || printsSecretEnv(args, isSecret)
	case "export", programSet:
		return listsEnvironment(program, args)
	case programDeclare, programTypeset:
		return listsVariables(args) || printsSecretVariable(args, isSecret)
	case programEcho, programPrintf:
		return expandsSecretVariable(args)
	}

	return false
}

// listsEnvironment reports whether export or set is run without a variable
// to set, which lists them.
func listsEnvironment(program string, args []string) bool {
	if program == programSet {
		return len(args) == 0
	}

	return len(args) == 0 || (len(args) == 1 && args[0] == "-p")
}

// printsSecretEnv reports whether printenv lists the environment or reads a
// variable that holds a secret. "printenv HOME" doesn't dump anything.
func printsSecretEnv(args []string, isSecret func(string) bool) bool {
	names := positional(args)

	return len(names) == 0 || slices.ContainsFunc(names, func(name string) bool {
		return isSecretName(name) || isSecret(name)
	})
}

// printsSecretVariable reports whether declare -p or typeset -p names a
// variable that holds a secret.
func printsSecretVariable(args []string, isSecret func(string) bool) bool {
	if !slices.ContainsFunc(args, func(arg string) bool { return isFlagCluster(arg, "p") }) {
		return false
	}

	return slices.ContainsFunc(positional(args), func(name string) bool {
		return isSecretName(name) || isSecret(name)
	})
}

// listsVariables reports whether declare or typeset has no arguments, or -x
// or -p and no names, which prints every variable or every exported one.
func listsVariables(args []string) bool {
	if len(args) == 0 {
		return true
	}

	if len(positional(args)) > 0 {
		return false
	}

	return slices.ContainsFunc(args, func(arg string) bool {
		return strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "--") && strings.ContainsAny(arg, "xp")
	})
}

// expandsSecretVariable reports whether echo or printf prints a variable
// whose name looks secret, such as echo "$GITHUB_TOKEN". Quotes are already
// stripped, so a single-quoted '$TOKEN', which is literal, matches too.
func expandsSecretVariable(args []string) bool {
	for _, arg := range args {
		// A variable inside a substitution is up to the command in it.
		stripped, _ := splitSubstitutions(arg)

		if slices.ContainsFunc(printedVariables(stripped), isSecretName) {
			return true
		}
	}

	return false
}

// fileCommands name files after --, so "git log -- env" is not a command
// that runs env.
const fileCommands = " git ls cat rm cp mv mkdir rmdir touch stat file du head tail less more grep rg find diff " +
	"wc chmod chown tar npm yarn pnpm cargo go make "

// showsToken reports whether "gh auth status" is asked to print the token.
func showsToken(program string, args []string) bool {
	if program != "gh" || !hasWords(args, []string{"auth", "status"}) {
		return false
	}

	return slices.ContainsFunc(args, func(arg string) bool {
		return arg == "--show-token" ||
			(strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "--") && strings.Contains(arg, "t"))
	})
}

// dumperPatterns returns the arguments to look for, from each line of the
// dumperSubcommands table for the program.
func dumperPatterns(program string) [][]string {
	var found [][]string

	for line := range strings.SplitSeq(dumperSubcommands, "\n") {
		if name, rest, ok := strings.Cut(line, " "); ok && name == program {
			found = append(found, strings.Fields(rest))
		}
	}

	return found
}

// runsDumperSubcommand matches the dumperSubcommands table.
func runsDumperSubcommand(program string, args []string) bool {
	return slices.ContainsFunc(dumperPatterns(program), func(pattern []string) bool {
		return hasWords(args, pattern)
	})
}

// hasWords reports whether the non-flag arguments contain patterns, in
// order but not necessarily adjacent, so "kubectl -n prod get secret x"
// matches get, secret*.
func hasWords(args, patterns []string) bool {
	next := 0

	for _, arg := range positional(args) {
		// A comma list such as "cm,secret" holds several words.
		for word := range strings.SplitSeq(arg, ",") {
			// path.Match's * stops at /, but "secret/db" should match secret*.
			if ok, _ := path.Match(patterns[next], strings.ReplaceAll(word, "/", "|")); ok {
				next++
				if next == len(patterns) {
					return true
				}
			}
		}
	}

	return false
}
