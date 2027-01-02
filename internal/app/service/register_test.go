package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/cli"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/userservice"
)

type absentLaunchdJob struct{}

func (absentLaunchdJob) Error() string { return "no such job" }
func (absentLaunchdJob) ExitCode() int { return 113 }

func TestRegisterOnly(t *testing.T) {
	for _, scenario := range []string{"fresh", "disable fails", "loaded job", "query fails", "existing plist", "existing spec", "late plist", "late spec", "dry run", "unsupported platform"} {
		t.Run(scenario, func(t *testing.T) {
			home := isolatedServiceHome(t)
			cfg := filepath.Join(home, "config")
			e := serviceEnvironment{root: filepath.Join(cfg, "term-llm", "services"), home: home, native: userservice.Native{OS: "darwin", Home: home, ConfigHome: cfg, UID: 501}}
			if scenario == "unsupported platform" {
				e.native.OS = "linux"
			}
			const kind = "web"
			plist := e.native.Path(kind)
			path := e.specPath(kind)
			writeExisting := func(path string) {
				t.Helper()
				must.NoErr(t, os.MkdirAll(filepath.Dir(path), 0700))
				must.NoErr(t, os.WriteFile(path, []byte("existing"), 0600))
			}
			if scenario == "existing plist" {
				writeExisting(plist)
			}
			if scenario == "existing spec" {
				writeExisting(path)
			}
			var calls []string
			e.native.Run = func(_ context.Context, name string, args ...string) ([]byte, error) {
				call := name + " " + strings.Join(args, " ")
				calls = append(calls, call)
				switch call {
				case "launchctl print gui/501":
					return nil, nil
				case "launchctl print gui/501/com.term-llm.web":
					if scenario == "loaded job" {
						return nil, nil
					}
					if scenario == "query fails" {
						return nil, errors.New("query failed")
					}
					return nil, absentLaunchdJob{}
				case "launchctl disable gui/501/com.term-llm.web":
					if _, err := os.Lstat(plist); !os.IsNotExist(err) {
						t.Fatalf("plist already visible before disable: %v", err)
					}
					if scenario == "disable fails" {
						return nil, errors.New("disable failed")
					}
					if scenario == "late plist" {
						writeExisting(plist)
					}
					if scenario == "late spec" {
						writeExisting(path)
					}
					return nil, nil
				default:
					t.Fatalf("unexpected native command: %s", call)
					return nil, nil
				}
			}
			cmd := &cli.Command{}
			cmd.SetContext(t.Context())
			var out strings.Builder
			cmd.SetOut(&out)
			cmd.SetErr(&out)
			opts := InstallOptions{RegisterOnly: true, DryRun: scenario == "dry run"}
			err := testApp().installInEnvironment(cmd, e, kind, nil, opts)
			if wantSuccess := scenario == "fresh" || scenario == "dry run"; (err == nil) != wantSuccess {
				t.Fatalf("install error = %v, want success %t", err, wantSuccess)
			}
			var wantCalls []string
			switch scenario {
			case "fresh", "disable fails", "late plist", "late spec":
				wantCalls = []string{"launchctl print gui/501", "launchctl print gui/501/com.term-llm.web", "launchctl disable gui/501/com.term-llm.web"}
			case "loaded job", "query fails":
				wantCalls = []string{"launchctl print gui/501", "launchctl print gui/501/com.term-llm.web"}
			}
			if !reflect.DeepEqual(calls, wantCalls) {
				t.Fatalf("native commands = %v, want %v", calls, wantCalls)
			}
			data, readErr := os.ReadFile(plist)
			switch scenario {
			case "fresh":
				if readErr != nil || !strings.Contains(string(data), "<key>RunAtLoad</key><true/>") || !strings.Contains(out.String(), "service start web --no-enable") {
					t.Fatalf("unexpected registration: %s / %v; output %s", data, readErr, &out)
				}
				must.NoErr(t, must.ErrOf(userservice.Load(path)))
			case "existing plist", "late plist":
				if readErr != nil || string(data) != "existing" {
					t.Fatalf("modified existing plist: %s / %v", data, readErr)
				}
			default:
				if !os.IsNotExist(readErr) {
					t.Fatalf("unexpected plist: %s / %v", data, readErr)
				}
			}
			if scenario == "existing spec" || scenario == "late spec" {
				if data, err := os.ReadFile(path); err != nil || string(data) != "existing" {
					t.Fatalf("modified existing spec: %s / %v", data, err)
				}
			} else if scenario != "fresh" && scenario != "late plist" {
				if _, err := os.Lstat(path); !os.IsNotExist(err) {
					t.Fatalf("unexpected service spec: %v", err)
				}
			}
		})
	}
}
