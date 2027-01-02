package cli

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

type customModeValue struct {
	dest *string
}

func (v customModeValue) String() string { return *v.dest }
func (v customModeValue) Set(s string) error {
	if s != "fast" && s != "slow" {
		return errors.New("must be fast or slow")
	}
	*v.dest = s
	return nil
}
func (customModeValue) Type() string { return "mode" }

func (customModeValue) CloneDetached() Value {
	return customModeValue{dest: new(string)}
}

func TestFlagSetParsingAllTypes(t *testing.T) {
	var (
		s   string
		b   bool
		b2  bool
		n   int
		n64 int64
		f64 float64
		f32 float32
		dur time.Duration
		arr []string
		slc []string
		m   string
	)
	fs := NewFlagSet("test", ContinueOnError)
	fs.StringVarP(&s, "provider", "p", "default", "provider name")
	fs.BoolVarP(&b, "search", "s", false, "enable search")
	fs.BoolVarP(&b2, "debug", "d", false, "enable debug")
	fs.IntVarP(&n, "turns", "n", 10, "max turns")
	fs.Int64Var(&n64, "chat-id", 0, "chat id")
	fs.Float64Var(&f64, "temp", 0.5, "temperature")
	fs.Float32Var(&f32, "ratio", 1.0, "ratio")
	fs.DurationVar(&dur, "timeout", 30*time.Second, "timeout")
	fs.StringArrayVarP(&arr, "file", "f", nil, "files")
	fs.StringSliceVar(&slc, "extensions", nil, "extensions")
	fs.Var(customModeValue{dest: &m}, "mode", "mode")

	args := []string{
		"pos1",
		"-sd",
		"-popenai",
		"--turns=42",
		"--chat-id", "9876543210",
		"--temp", "0.75",
		"--ratio=0.25",
		"--timeout", "2m",
		"-f", "a,b.go", "-f", "c.go",
		"--extensions", "one,two", "--extensions=three",
		"--mode", "fast",
		"-",
		"--",
		"--not-a-flag", "pos2",
	}
	must.NoErr(t, fs.Parse(args))

	if s != "openai" || !b || !b2 || n != 42 || n64 != 9876543210 || f64 != 0.75 || f32 != 0.25 || dur != 2*time.Minute || m != "fast" {
		t.Fatalf("parsed values mismatch: s=%q b=%v b2=%v n=%d n64=%d f64=%v f32=%v dur=%v m=%q", s, b, b2, n, n64, f64, f32, dur, m)
	}
	if !slices.Equal(arr, []string{"a,b.go", "c.go"}) {
		t.Fatalf("StringArray = %v, want [a,b.go c.go]", arr)
	}
	if !slices.Equal(slc, []string{"one", "two", "three"}) {
		t.Fatalf("StringSlice = %v, want [one two three]", slc)
	}
	if !slices.Equal(fs.Args(), []string{"pos1", "-", "--not-a-flag", "pos2"}) {
		t.Fatalf("Args = %v", fs.Args())
	}
	if fs.ArgsLenAtDash() != 2 {
		t.Fatalf("ArgsLenAtDash = %d, want 2", fs.ArgsLenAtDash())
	}
	if got, err := fs.GetString("provider"); err != nil || got != "openai" {
		t.Fatalf("GetString = %q, %v", got, err)
	}
	if got, err := fs.GetDuration("timeout"); err != nil || got != 2*time.Minute {
		t.Fatalf("GetDuration = %v, %v", got, err)
	}
	if got, err := fs.GetStringArray("file"); err != nil || !slices.Equal(got, []string{"a,b.go", "c.go"}) {
		t.Fatalf("GetStringArray = %v, %v", got, err)
	}
}

func TestFlagSetNoOptDefVal(t *testing.T) {
	t.Run("bare long and short do not consume next positional", func(t *testing.T) {
		var resume string
		fs := NewFlagSet("chat", ContinueOnError)
		fs.StringVarP(&resume, "resume", "r", "", "resume session")
		fs.Lookup("resume").NoOptDefVal = " "

		must.NoErr(t, fs.Parse([]string{"-r", "hello"}))
		if resume != " " {
			t.Fatalf("resume = %q, want single space", resume)
		}
		if !slices.Equal(fs.Args(), []string{"hello"}) {
			t.Fatalf("args = %v, want [hello]", fs.Args())
		}
	})

	t.Run("inline equals supplies explicit value", func(t *testing.T) {
		var resume string
		fs := NewFlagSet("chat", ContinueOnError)
		fs.StringVarP(&resume, "resume", "r", "", "resume session")
		fs.Lookup("resume").NoOptDefVal = " "

		must.NoErr(t, fs.Parse([]string{"--resume=sess-123", "hello"}))
		if resume != "sess-123" {
			t.Fatalf("resume = %q, want sess-123", resume)
		}
		if !slices.Equal(fs.Args(), []string{"hello"}) {
			t.Fatalf("args = %v, want [hello]", fs.Args())
		}
	})

	t.Run("short inline equals supplies explicit value", func(t *testing.T) {
		var resume string
		fs := NewFlagSet("chat", ContinueOnError)
		fs.StringVarP(&resume, "resume", "r", "", "resume session")
		fs.Lookup("resume").NoOptDefVal = " "

		must.NoErr(t, fs.Parse([]string{"-r=sess-9"}))
		if resume != "sess-9" {
			t.Fatalf("resume = %q, want sess-9", resume)
		}
	})
}

func TestFlagSetInterspersedFalse(t *testing.T) {
	var url string
	fs := NewFlagSet("gh", ContinueOnError)
	fs.SetInterspersed(false)
	fs.StringVar(&url, "url", "", "proxy url")

	must.NoErr(t, fs.Parse([]string{"--url", "https://proxy.test", "pr", "view", "123", "--json", "title"}))
	if url != "https://proxy.test" {
		t.Fatalf("url = %q", url)
	}
	want := []string{"pr", "view", "123", "--json", "title"}
	if !slices.Equal(fs.Args(), want) {
		t.Fatalf("args = %v, want %v", fs.Args(), want)
	}
}

func TestFlagSetAliasedChangedBitsIndependent(t *testing.T) {
	var noAuth bool
	fs := NewFlagSet("serve", ContinueOnError)
	fs.BoolVar(&noAuth, "no-auth", false, "disable auth")
	fs.BoolVar(&noAuth, "allow-no-auth", false, "alias")
	must.NoErr(t, fs.MarkHidden("allow-no-auth"))

	must.NoErr(t, fs.Parse([]string{"--no-auth"}))
	if !noAuth || !fs.Changed("no-auth") || fs.Changed("allow-no-auth") {
		t.Fatalf("noAuth=%v changed(no-auth)=%v changed(allow-no-auth)=%v", noAuth, fs.Changed("no-auth"), fs.Changed("allow-no-auth"))
	}
}

func TestFlagSetDeprecatedAndErrors(t *testing.T) {
	var old bool
	var out bytes.Buffer
	fs := NewFlagSet("test", ContinueOnError)
	fs.SetOutput(&out)
	fs.BoolVar(&old, "no-decay", false, "deprecated")
	must.NoErr(t, fs.MarkDeprecated("no-decay", "use --decay"))

	must.NoErr(t, fs.Parse([]string{"--no-decay"}))
	if !strings.Contains(out.String(), "Flag --no-decay has been deprecated, use --decay") {
		t.Fatalf("deprecation warning = %q", out.String())
	}

	if err := fs.Parse([]string{"--unknown"}); err == nil || !strings.Contains(err.Error(), "unknown flag: --unknown") {
		t.Fatalf("err = %v", err)
	}
	if err := fs.Parse([]string{"-z"}); err == nil || !strings.Contains(err.Error(), "unknown shorthand flag: 'z' in -z") {
		t.Fatalf("err = %v", err)
	}
	if err := fs.Parse([]string{"--help"}); !errors.Is(err, ErrHelp) {
		t.Fatalf("err = %v, want ErrHelp", err)
	}
}

func TestCloneDetachedIsolatesMutation(t *testing.T) {
	var host string
	var port int
	var origins []string
	var mode string
	src := NewFlagSet("serve", ContinueOnError)
	src.StringVar(&host, "host", "127.0.0.1", "host")
	src.IntVar(&port, "port", 8080, "port")
	src.StringArrayVar(&origins, "cors-origin", nil, "origins")
	src.Var(customModeValue{dest: &mode}, "mode", "mode")

	host = "0.0.0.0"
	port = 9999
	origins = []string{"https://live.example"}
	mode = "slow"
	src.Lookup("host").Changed = true

	cloned, cleanup := CloneDetached("launch", src)
	defer cleanup()
	must.NoErr(t, cloned.Parse([]string{"--port", "8081", "--cors-origin", "https://svc.example", "--mode", "fast"}))

	if got, _ := cloned.GetString("host"); got != "127.0.0.1" {
		t.Fatalf("cloned host = %q, want default 127.0.0.1", got)
	}
	if cloned.Changed("host") {
		t.Fatal("cloned host should not inherit Changed=true")
	}
	if got, _ := cloned.GetInt("port"); got != 8081 {
		t.Fatalf("cloned port = %d, want 8081", got)
	}
	if host != "0.0.0.0" || port != 9999 || !slices.Equal(origins, []string{"https://live.example"}) {
		t.Fatalf("source mutated: host=%q port=%d origins=%v", host, port, origins)
	}
	cleanup()
	if mode != "slow" {
		t.Fatalf("custom value not restored: mode=%q", mode)
	}
}

func TestCloneDetachedPreservesAliasedSharedDestination(t *testing.T) {
	var noAuth bool
	src := NewFlagSet("serve", ContinueOnError)
	src.BoolVar(&noAuth, "no-auth", false, "disable auth")
	src.BoolVar(&noAuth, "allow-no-auth", false, "alias for --no-auth")
	must.NoErr(t, src.MarkHidden("allow-no-auth"))

	for _, tc := range []struct {
		name          string
		args          []string
		wantVal       bool
		wantNoAuthChg bool
		wantAllowChg  bool
	}{
		{"alias alone", []string{"--allow-no-auth"}, true, false, true},
		{"primary alone", []string{"--no-auth"}, true, true, false},
		{"alias overrides primary false", []string{"--no-auth=false", "--allow-no-auth=true"}, true, true, true},
		{"primary false overrides alias true", []string{"--allow-no-auth=true", "--no-auth=false"}, false, true, true},
		{"alias false overrides primary true", []string{"--no-auth=true", "--allow-no-auth=false"}, false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cloned, cleanup := CloneDetached("launch", src)
			defer cleanup()
			must.NoErr(t, cloned.Parse(tc.args))
			gotNoAuth, err := cloned.GetBool("no-auth")
			must.NoErr(t, err)
			gotAllow, err := cloned.GetBool("allow-no-auth")
			must.NoErr(t, err)
			if gotNoAuth != tc.wantVal || gotAllow != tc.wantVal {
				t.Fatalf("values: no-auth=%v allow-no-auth=%v, want %v", gotNoAuth, gotAllow, tc.wantVal)
			}
			if cloned.Changed("no-auth") != tc.wantNoAuthChg || cloned.Changed("allow-no-auth") != tc.wantAllowChg {
				t.Fatalf("changed: no-auth=%v allow=%v, want %v/%v",
					cloned.Changed("no-auth"), cloned.Changed("allow-no-auth"), tc.wantNoAuthChg, tc.wantAllowChg)
			}
			if noAuth {
				t.Fatal("live noAuth destination was mutated")
			}
		})
	}
}

func TestCloneDetachedCustomEmptyAndStringArrayDefaults(t *testing.T) {
	var mode string // starts empty (not valid for customModeValue.Set)
	var files []string
	src := NewFlagSet("test", ContinueOnError)
	src.Var(customModeValue{dest: &mode}, "mode", "mode")
	src.StringArrayVar(&files, "file", []string{"a,b.go", "c.go"}, "files")

	cloned, cleanup := CloneDetached("launch", src)
	defer cleanup()
	must.NoErr(t, cloned.Parse([]string{"--mode", "fast"}))
	gotFiles, err := cloned.GetStringArray("file")
	must.NoErr(t, err)
	if !slices.Equal(gotFiles, []string{"a,b.go", "c.go"}) {
		t.Fatalf("default StringArray mangled across CloneDetached: %v", gotFiles)
	}
	cleanup()
	if mode != "" {
		t.Fatalf("live empty custom mode mutated to %q", mode)
	}
}

func TestGetStringTypeCheckAndOptionalFlagUsages(t *testing.T) {
	fs := NewFlagSet("test", ContinueOnError)
	fs.Int("port", 8080, "port")
	fs.StringP("resume", "r", "", "resume session")
	fs.Lookup("resume").NoOptDefVal = " "
	fs.String("pprof", "", "pprof port")
	fs.Lookup("pprof").NoOptDefVal = "0"

	if _, err := fs.GetString("port"); err == nil {
		t.Fatal("expected GetString on int flag to return type mismatch error")
	}
	usages := fs.FlagUsages()
	if !strings.Contains(usages, "-r, --resume[=string]") || !strings.Contains(usages, "--pprof[=string]") {
		t.Fatalf("expected optional value markers in FlagUsages:\n%s", usages)
	}
	must.NoErr(t, fs.Parse([]string{"-test.paniconexit0", "-test.timeout=10m", "--port", "9090"}))
	if got, _ := fs.GetInt("port"); got != 9090 {
		t.Fatalf("port = %d, want 9090", got)
	}
}
