package redact

import "strings"

// printedText returns the text that echo or printf writes, with the escapes
// decoded. echo -n and -e are flags, and a printf format is filled in with
// its operands, one pass for each set of them. The result is false when the
// text would cost more work than the analysis has left (see
// analysisState.charge): a format and many operands print their product.
func printedText(cmd command, state *analysisState) (string, bool) {
	args := cmd.args

	if cmd.program == programEcho {
		for len(args) > 0 && isEchoFlag(args[0]) {
			args = args[1:]
		}

		text := decodeEscapes(strings.Join(args, " "))

		return text, state.charge(len(text))
	}

	if len(args) > 0 && args[0] == "--" {
		args = args[1:]
	}

	if len(args) == 0 {
		return "", true
	}

	return printfText(decodeEscapes(args[0]), args[1:], state)
}

func isEchoFlag(arg string) bool {
	return len(arg) > 1 && arg[0] == '-' && strings.Trim(arg[1:], "neE") == ""
}

// printfText fills in the % directives of format with the operands, and
// repeats the format while operands are left. Each pass is charged for the
// whole format, whatever it prints.
func printfText(format string, operands []string, state *analysisState) (string, bool) {
	var out strings.Builder

	used := 0

	for {
		before := used
		out.WriteString(fillFormat(format, operands, &used))

		if !state.charge(len(format)) {
			return "", false
		}

		if used >= len(operands) || used == before {
			return out.String(), state.charge(out.Len())
		}
	}
}

// fillFormat writes format once, replacing each directive that is not %% by
// the next operand.
func fillFormat(format string, operands []string, used *int) string {
	var out strings.Builder

	for pos := 0; pos < len(format); pos++ {
		if format[pos] != '%' || pos+1 >= len(format) {
			out.WriteByte(format[pos])

			continue
		}

		if format[pos+1] == '%' {
			out.WriteByte('%')

			pos++

			continue
		}

		// Skip the flags and the width up to the letter that ends the directive.
		for pos+1 < len(format) && !isLetter(format[pos+1]) {
			pos++
		}

		pos++

		if *used < len(operands) {
			out.WriteString(operands[*used])

			*used++
		}
	}

	return out.String()
}

func isLetter(char byte) bool {
	return (char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z')
}

// decodeEscapes decodes the backslash escapes that echo -e, printf and $'...'
// read.
func decodeEscapes(text string) string {
	if !strings.Contains(text, `\`) {
		return text
	}

	var out strings.Builder

	for pos := 0; pos < len(text); pos++ {
		if text[pos] != '\\' || pos+1 >= len(text) {
			out.WriteByte(text[pos])

			continue
		}

		var decoded string

		decoded, pos = decodeEscape(text, pos+1)
		out.WriteString(decoded)
	}

	return out.String()
}
