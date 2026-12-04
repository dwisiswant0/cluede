package redact

import (
	"slices"
	"strings"
)

// feedSinks are the programs that read a pipe and print a count or a
// digest, or send it elsewhere, so they do not pass a script on. Any other
// program might, and the feed goes through it: an unknown case fails closed.
const feedSinks = " wc md5sum md5 sha1sum sha224sum sha256sum sha384sum sha512sum shasum cksum b3sum curl wget gh "

// feed says what reads the text that a command prints.
type feed struct {
	kind feedKind
	// reader is the index of the command that reads it.
	reader int
}

// stdoutFeeds returns for each command what reads its stdout, given for each
// command what it does with its own stdin, as in
// cat <<EOF | sed s/a/b/ | bash: the commands in between pass it on, unless
// they are a sink. It makes one pass from the end, so a long pipeline costs
// a step per command.
func stdoutFeeds(cmds []command, kinds []feedKind) []feed {
	feeds := make([]feed, len(cmds))

	for next := len(cmds) - 1; next > 0; next-- {
		pos := next - 1
		if !cmds[pos].piped {
			continue
		}

		if kinds[next] != feedNone {
			feeds[pos] = feed{kind: kinds[next], reader: next}
		} else if !cmds[next].viaXargs && !strings.Contains(feedSinks, " "+cmds[next].program+" ") {
			feeds[pos] = feeds[next]
		}
	}

	return feeds
}

// group is a loop or brace group whose commands read the stdin of the group.
type group struct {
	end   int
	names bool
}

// flowTracker follows the file names that the stdin of each command carries
// through pipes and groups:
//
//	ls .env | xargs sed -i ...
//	ls .env | while read f; do sed -i ... "$f"; done
//	while read f; do ...; done < <(find . -name .env)
//	ls .env | { read f; sed -i ... "$f"; }
type flowTracker struct {
	cmds []command
	// closers is, for the command that opens a group, the index of the one
	// that closes it, or -1.
	closers []int
	groups  []group
	// namedGroups counts the open groups whose stdin carries names.
	namedGroups int
	// piped is true when the pipe that feeds the next command carries names.
	piped bool
}

func newFlowTracker(cmds []command) *flowTracker {
	closers := make([]int, len(cmds))

	var open []int

	for pos, cmd := range cmds {
		closers[pos] = -1

		switch word := firstWord(cmd); {
		case opensGroup(word):
			open = append(open, pos)
		case (word == "done" || word == "}") && len(open) > 0:
			closers[open[len(open)-1]] = pos
			open = open[:len(open)-1]
		}
	}

	return &flowTracker{cmds: cmds, closers: closers, groups: nil, namedGroups: 0, piped: false}
}

func firstWord(cmd command) string {
	if len(cmd.words) == 0 {
		return ""
	}

	return cmd.words[0]
}

func opensGroup(word string) bool {
	switch word {
	case "{", "while", "until", "for", "select":
		return true
	}

	return false
}

// stdinNames reports whether the stdin of the command at pos carries the name
// of a sensitive file: the pipe, the group it is in or opens, or the script
// it runs in.
func (f *flowTracker) stdinNames(pos int, env *shellEnv) bool {
	if end := f.closers[pos]; end >= 0 && redirectsNames(f.cmds[end]) {
		return true // while read f; do ...; done < <(find ...)
	}

	return f.piped || f.namedGroups > 0 || env.stdinNames
}

// after records the command at pos, after analysis, where names is what
// stdinNames returned for it.
func (f *flowTracker) after(pos int, part commandFacts, names bool) {
	for len(f.groups) > 0 && f.groups[len(f.groups)-1].end <= pos {
		if f.groups[len(f.groups)-1].names {
			f.namedGroups--
		}

		f.groups = f.groups[:len(f.groups)-1]
	}

	if end := f.closers[pos]; end >= 0 {
		opened := group{end: end, names: names}
		f.groups = append(f.groups, opened)

		if opened.names {
			f.namedGroups++
		}
	}

	f.piped = f.cmds[pos].piped && (f.piped || part.listsSensitivePath)
}

// redirectsNames reports whether the command reads its stdin from a file or
// a substitution that names a sensitive path.
func redirectsNames(cmd command) bool {
	return slices.ContainsFunc(cmd.redirects, func(redir redirect) bool {
		return redir.op == "<" && namesSensitivePath(redir.target)
	})
}

// inertPrograms do nothing to a file by themselves: the shell keywords that
// a loop body is made of, and the commands that only print or test.
const inertPrograms = " read done fi esac echo printf true false : cd pwd sleep "

func isInert(cmd command) bool { return strings.Contains(inertPrograms, " "+cmd.program+" ") }

// readsNamedFiles reports whether cmd reads the files whose names reach it
// from a pipe, through xargs, or from a variable that a loop set: the result
// holds them, whatever the program is.
func readsNamedFiles(cmd command, in streams, env *shellEnv) bool {
	return (in.namesIn && cmd.viaXargs && cmd.program != "") || env.usesPath(cmd)
}

// consumesNames reports whether cmd runs a program that is not a reader on
// the file names that its stdin carries: xargs sed -i.
func consumesNames(cmd command, in streams, reader bool) bool {
	return in.namesIn && cmd.viaXargs && cmd.program != "" && !reader && !isInert(cmd)
}
