package redact

import (
	"slices"
	"strings"
)

// wordUse says what a word of a command is for.
type wordUse uint8

const (
	// usePath: a file name, or anything else the program is given.
	usePath wordUse = iota
	// usePattern: a pattern that grep, rg or ag searches for.
	usePattern
	// useCode: the program text of an interpreter: python3 -c CODE.
	useCode
	// useGlobFlag: a cluster of short flags that ends in a file name or glob
	// that a flag takes attached to it: rg -g.env.
	useGlobFlag
)

// flagRegexp is the long flag that gives a pattern of a search.
const flagRegexp = "--regexp"

// codeFlags are the interpreter flags that are followed by the program text.
const codeFlags = "ceEpr"

// wordUses classifies the words of a command that are not file names: the
// pattern of a search and the code of an interpreter.
func wordUses(cmd command) []wordUse {
	uses := make([]wordUse, len(cmd.words))

	switch {
	case cmd.program == "git":
		if sub := slices.Index(cmd.args, "grep"); sub >= 0 {
			markPatterns(uses, cmd.at+1+sub+1, cmd.args[sub+1:], gitGrepFlags())
		}

		for pos := cmd.at + 1; pos < len(cmd.words); pos++ {
			if strings.HasPrefix(cmd.words[pos], "--grep=") {
				uses[pos] = usePattern
			}
		}
	case roleOf(cmd.program)&roleInterpreter != 0:
		for pos := cmd.at + 1; pos+1 < len(cmd.words); pos++ {
			if isFlagCluster(cmd.words[pos], codeFlags) {
				uses[pos+1] = useCode
			}
		}
	default:
		if flags, ok := searchFlagsOf(cmd.program); ok {
			markGlobFlags(uses, cmd.at+1, cmd.args, flags)
			markPatterns(uses, cmd.at+1, cmd.args, flags)
		}
	}

	return uses
}

// searchFlags are the flags of a search program that are known. A flag that
// is not here is one whose value, if it has one, cannot be told from the
// pattern, so no operand of the command is taken for the pattern.
type searchFlags struct {
	// bools, values and paths are short flag letters: without a value, with
	// a value that is not a file name, and with a file name or a glob.
	bools, values, paths string
	// longBools, longValues and longPaths are the same for long flags, each
	// between spaces. A long flag with = holds its value.
	longBools, longValues, longPaths string
}

func grepFlags() searchFlags {
	return searchFlags{
		bools:  "EFGPHhiIlLnoqsvwxzZabcrRTUuVy0123456789",
		values: "ABCDdm",
		paths:  "",
		longBools: " --recursive --dereference-recursive --ignore-case --no-ignore-case --invert-match " +
			"--word-regexp --line-regexp --count --files-with-matches --files-without-match --only-matching " +
			"--quiet --silent --no-messages --line-number --with-filename --no-filename --null --text " +
			"--extended-regexp --fixed-strings --basic-regexp --perl-regexp --initial-tab --null-data " +
			"--byte-offset --line-buffered ",
		longValues: " --max-count --context --after-context --before-context --label --binary-files " +
			"--devices --directories ",
		longPaths: " --include --exclude --exclude-dir --exclude-from ",
	}
}

func gitGrepFlags() searchFlags {
	return searchFlags{
		bools:  "aiIvwWpnhHlLcoqzEFGP0123456789",
		values: "ABC",
		paths:  "",
		longBools: " --cached --no-index --untracked --exclude-standard --no-exclude-standard --text " +
			"--ignore-case --invert-match --word-regexp --line-number --column --null --count --name-only " +
			"--files-with-matches --files-without-match --only-matching --quiet --heading --break --full-name " +
			"--show-function --function-context --extended-regexp --fixed-strings --basic-regexp " +
			"--perl-regexp --all-match --and --or --not --no-color --color ",
		longValues: " --max-depth --context --after-context --before-context --threads ",
		longPaths:  "",
	}
}

func rgFlags() searchFlags {
	return searchFlags{
		bools:  "hHiIlLnNoqsSuUvVwxzcaFPbp0.",
		values: "ABCEjmMtTrd",
		paths:  "g",
		longBools: " --hidden --no-ignore --ignore-case --smart-case --case-sensitive --line-number " +
			"--no-line-number --with-filename --no-filename --files-with-matches --files-without-match " +
			"--count --count-matches --only-matching --quiet --invert-match --word-regexp --line-regexp " +
			"--fixed-strings --multiline --follow --text --binary --unrestricted --no-messages --heading " +
			"--no-heading --column --json --stats --vimgrep --null --trim --search-zip --pcre2 ",
		longValues: " --max-count --context --after-context --before-context --max-depth --threads --type " +
			"--type-not --replace --encoding --colors --color --sort --sortr --max-columns --max-filesize ",
		longPaths: " --glob --iglob --ignore-file ",
	}
}

func agFlags() searchFlags {
	return searchFlags{
		bools:  "afFhHilLnNoOpqQrRsStuUvwWxzZ0",
		values: "ABCm",
		paths:  "Gg",
		longBools: " --hidden --ignore-case --smart-case --case-sensitive --line-numbers --nonumbers " +
			"--filename --nofilename --files-with-matches --count --literal --word-regexp --invert-match " +
			"--recurse --unrestricted --follow --column --nocolor --silent --stats ",
		longValues: " --after --before --context --max-count --depth ",
		longPaths:  " --ignore --ignore-dir --file-search-regex ",
	}
}

func searchFlagsOf(program string) (searchFlags, bool) {
	switch program {
	case "grep", "egrep", "fgrep", "zgrep":
		return grepFlags(), true
	case "rg":
		return rgFlags(), true
	case "ag":
		return agFlags(), true
	}

	return searchFlags{bools: "", values: "", paths: "", longBools: "", longValues: "", longPaths: ""}, false
}

// markPatterns marks the pattern of a search: the words after -e, in
// --regexp, or else the first operand. -f FILE gives the patterns in a file,
// so then no operand is one. uses[base:] are the words of args. A flag that
// is not in flags leaves nothing marked: the exemption of a pattern is
// narrow, and an unknown case counts every word as a file name.
func markPatterns(uses []wordUse, base int, args []string, flags searchFlags) {
	var patterns []int

	given := false

	// What follows -- is an operand, not a flag.
	end := slices.Index(args, "--")
	if end < 0 {
		end = len(args)
	}

	first := end + 1

	for pos := 0; pos < end; pos++ {
		if !strings.HasPrefix(args[pos], "-") || args[pos] == "-" {
			first = min(first, pos)

			continue
		}

		read := flags.read(args, pos)
		if !read.known {
			return
		}

		patterns = append(patterns, read.patterns...)
		given = given || read.given
		pos += read.used
	}

	if !given {
		patterns = append(patterns, first)
	}

	markWords(uses, base, patterns, usePattern)
}

// markGlobFlags marks the words of args that are a cluster of short flags
// ending in a file name or glob that a flag takes attached to it: -g.env.
// Unlike the pattern, a file name is checked whatever the other flags are, so
// a flag that is not in flags does not stop it.
func markGlobFlags(uses []wordUse, base int, args []string, flags searchFlags) {
	for pos, arg := range args {
		switch {
		case arg == "--":
			return // what follows is an operand
		case strings.HasPrefix(arg, "-") && flags.attachedPath(arg) != "":
			uses[base+pos] = useGlobFlag
		}
	}
}

// markWords marks the words of args at the indexes as used as use.
func markWords(uses []wordUse, base int, indexes []int, use wordUse) {
	for _, pos := range indexes {
		if base+pos < len(uses) {
			uses[base+pos] = use
		}
	}
}

// flagRead is what the flag at one word of a search says.
type flagRead struct {
	// used is how many words after the flag it takes as its value.
	used int
	// patterns are the indexes of the words that it makes patterns.
	patterns []int
	// given is true when it gives the patterns of the search.
	given bool
	// known is false for a flag that is not in the tables.
	known bool
}

// read reads the flag at args[pos].
func (flags searchFlags) read(args []string, pos int) flagRead {
	arg := args[pos]

	if strings.HasPrefix(arg, "--") {
		return flags.readLong(args, pos)
	}

	cluster := arg[1:]

	for at, letter := range cluster {
		last := at == len(cluster)-1

		switch {
		case letter == 'e' && last:
			return flagRead{used: 1, patterns: []int{pos + 1}, given: true, known: true}
		case letter == 'e':
			return flagRead{used: 0, patterns: []int{pos}, given: true, known: true} // -eKEY
		case letter == 'f':
			return flagRead{used: b2i(last), patterns: nil, given: true, known: true} // the patterns are in a file
		case strings.ContainsRune(flags.values+flags.paths, letter):
			return flagRead{used: b2i(last), patterns: nil, given: false, known: true}
		case !strings.ContainsRune(flags.bools, letter):
			return flagRead{used: 0, patterns: nil, given: false, known: false}
		}
	}

	return flagRead{used: 0, patterns: nil, given: false, known: true}
}

// attachedPath returns the file name or glob that a short flag of the word
// takes attached to it, as in -ng.env, or "" when it has none. A letter that
// is not known may be a path flag too, so the search goes on after it.
func (flags searchFlags) attachedPath(word string) string {
	if strings.HasPrefix(word, "--") {
		return ""
	}

	cluster := word[1:]

	for at, letter := range cluster {
		switch {
		case strings.ContainsRune(flags.paths, letter):
			return cluster[at+1:]
		case strings.ContainsRune(flags.values, letter) || letter == 'e' || letter == 'f':
			return "" // the rest of the cluster is the value of a flag that is not a path
		}
	}

	return ""
}

// readLong reads the long flag at args[pos].
func (flags searchFlags) readLong(args []string, pos int) flagRead {
	name, _, attached := strings.Cut(args[pos], "=")
	given := name == flagRegexp || name == "--file"

	switch {
	case name == flagRegexp && attached:
		return flagRead{used: 0, patterns: []int{pos}, given: true, known: true}
	case name == flagRegexp:
		return flagRead{used: 1, patterns: []int{pos + 1}, given: true, known: true}
	case attached:
		return flagRead{used: 0, patterns: nil, given: given, known: true}
	case given:
		return flagRead{used: 1, patterns: nil, given: true, known: true}
	case strings.Contains(flags.longBools, " "+name+" "):
		return flagRead{used: 0, patterns: nil, given: false, known: true}
	case strings.Contains(flags.longValues+flags.longPaths, " "+name+" "):
		return flagRead{used: 1, patterns: nil, given: false, known: true}
	}

	return flagRead{used: 0, patterns: nil, given: false, known: false}
}
