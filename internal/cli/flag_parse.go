package cli

import (
	"errors"
	"fmt"
	"os"
	"strings"
)

// ErrHelp is returned when --help or -h is invoked on a FlagSet without an explicit help flag.
var ErrHelp = errors.New("help requested")

// Parse parses flag definitions from the argument list (which should not include the command name).
func (f *FlagSet) Parse(arguments []string) error {
	return f.parse(arguments, false)
}

func (f *FlagSet) parse(arguments []string, ignoreUnknown bool) error {
	f.parsed = true
	f.args = make([]string, 0, len(arguments))
	f.argsLenAtDash = -1

	args := arguments
	for len(args) > 0 {
		s := args[0]
		args = args[1:]
		if len(s) == 0 || s[0] != '-' || len(s) == 1 {
			if !f.interspersed {
				f.args = append(f.args, s)
				f.args = append(f.args, args...)
				return nil
			}
			f.args = append(f.args, s)
			continue
		}
		if s[1] == '-' {
			if len(s) == 2 { // "--" terminates flags
				f.argsLenAtDash = len(f.args)
				f.args = append(f.args, args...)
				return nil
			}
			var err error
			args, err = f.parseLongArg(s, args, ignoreUnknown)
			if err != nil {
				return f.handleParseError(err)
			}
			continue
		}
		var err error
		args, err = f.parseShortArg(s, args, ignoreUnknown)
		if err != nil {
			return f.handleParseError(err)
		}
	}
	return nil
}

func (f *FlagSet) handleParseError(err error) error {
	switch f.errorHandling {
	case ContinueOnError:
		return err
	case ExitOnError:
		if errors.Is(err, ErrHelp) {
			os.Exit(0)
		}
		os.Exit(2)
	case PanicOnError:
		panic(err)
	}
	return err
}

func (f *FlagSet) parseLongArg(s string, args []string, ignoreUnknown bool) ([]string, error) {
	body := s[2:]
	if len(body) == 0 || body[0] == '-' || body[0] == '=' {
		if ignoreUnknown {
			return args, nil
		}
		return args, fmt.Errorf("bad flag syntax: %s", s)
	}
	name, value, hasEq := strings.Cut(body, "=")
	flag := f.Lookup(name)
	if flag == nil {
		if name == "help" {
			return args, ErrHelp
		}
		if ignoreUnknown {
			return skipUnknownFlagValue(args, hasEq), nil
		}
		return args, fmt.Errorf("unknown flag: --%s", name)
	}
	if !hasEq {
		if flag.NoOptDefVal != "" {
			value = flag.NoOptDefVal
		} else if len(args) > 0 {
			value = args[0]
			args = args[1:]
		} else {
			return args, fmt.Errorf("flag needs an argument: --%s", name)
		}
	}
	if err := f.applyFlagValue(flag, value); err != nil {
		return args, err
	}
	return args, nil
}

func (f *FlagSet) parseShortArg(s string, args []string, ignoreUnknown bool) ([]string, error) {
	shorthands := s[1:]
	if strings.HasPrefix(shorthands, "test.") {
		return args, nil
	}
	for len(shorthands) > 0 {
		c := shorthands[0]
		rest := shorthands[1:]
		flag := f.ShorthandLookup(string(c))
		if flag == nil {
			if c == 'h' {
				return args, ErrHelp
			}
			if ignoreUnknown {
				if len(rest) > 0 && rest[0] == '=' {
					return args, nil
				}
				return skipUnknownFlagValue(args, false), nil
			}
			return args, fmt.Errorf("unknown shorthand flag: %q in -%s", rune(c), shorthands)
		}

		var value string
		switch {
		case len(rest) > 0 && rest[0] == '=':
			value = rest[1:]
			shorthands = ""
		case flag.NoOptDefVal != "":
			value = flag.NoOptDefVal
			shorthands = rest
		case len(rest) > 0:
			value = rest
			shorthands = ""
		case len(args) > 0:
			value = args[0]
			args = args[1:]
			shorthands = ""
		default:
			return args, fmt.Errorf("flag needs an argument: %q in -%s", rune(c), shorthands)
		}
		if err := f.applyFlagValue(flag, value); err != nil {
			return args, err
		}
	}
	return args, nil
}

func (f *FlagSet) applyFlagValue(flag *Flag, value string) error {
	if flag.Deprecated != "" {
		_, _ = fmt.Fprintf(f.Output(), "Flag --%s has been deprecated, %s\n", flag.Name, flag.Deprecated)
	}
	if err := flag.Value.Set(value); err != nil {
		return formatDefaultError(flag.Name, value, err)
	}
	flag.Changed = true
	return nil
}

func skipUnknownFlagValue(args []string, hasEq bool) []string {
	if hasEq || len(args) == 0 {
		return args
	}
	if len(args[0]) > 0 && args[0][0] == '-' {
		return args
	}
	return args[1:]
}
