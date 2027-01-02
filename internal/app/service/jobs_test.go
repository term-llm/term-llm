package service

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/cli"
	"github.com/term-llm/term-llm/internal/filelock"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/userservice"
)

func jobsChoice(enabled bool) *bool { return &enabled }

func TestServiceInstallWithJobsPersists(t *testing.T) {
	home := isolatedServiceHome(t)
	config := filepath.Join(home, "config")
	e := serviceEnvironment{root: filepath.Join(config, "term-llm", "services"), home: home, native: userservice.Native{OS: "linux", Home: home, ConfigHome: config, UID: 501}}
	a := testApp()
	var launched []string
	a.ReplaceProcess = func(_ string, args, _ []string) error {
		launched = args
		return nil
	}
	t.Chdir(home) // The runner changes directory; restore it afterwards.
	secrets := filepath.Join(home, "secrets.env")
	must.NoErr(t, os.WriteFile(secrets, []byte("TERM_LLM_JOBS_TOKEN=external-token\n"), 0o600))

	bearer := []string{"--auth", "bearer", "--port", "18181"}
	external := append(slices.Clone(bearer), "--jobs-server", "http://127.0.0.1:9000")
	for _, step := range []struct {
		name     string
		args     []string // nil is a bare reinstall
		secrets  string
		choice   *bool
		wantJobs bool
		wantErr  string
	}{
		{name: "default off", args: bearer, secrets: secrets},
		{name: "enable keeps settings", choice: jobsChoice(true), wantJobs: true},
		{name: "bare reinstall", wantJobs: true},
		{name: "replaced arguments", args: bearer, wantJobs: true},
		{name: "replacement passkey rejected", args: []string{"--auth", "passkey"}, wantJobs: true, wantErr: "bearer"},
		{name: "replacement external routing rejected", args: external, wantJobs: true, wantErr: "--jobs-server"},
		{name: "disable with external routing", args: external, choice: jobsChoice(false)},
		{name: "enable with saved external routing rejected", choice: jobsChoice(true), wantErr: "--jobs-server"},
		{name: "disabled stays off"},
	} {
		cmd := &cli.Command{}
		cmd.SetContext(t.Context())
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		before, _ := os.ReadFile(e.specPath("web"))
		opts := InstallOptions{NoStart: true, Custom: step.args != nil, SecretsFile: step.secrets, WithJobs: step.choice}
		err := a.installInEnvironment(cmd, e, "web", step.args, opts)
		if step.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), step.wantErr) {
				t.Fatalf("%s: error = %v, want %q", step.name, err, step.wantErr)
			}
			if after, _ := os.ReadFile(e.specPath("web")); !bytes.Equal(before, after) {
				t.Fatalf("%s: rejected install changed the specification", step.name)
			}
		} else if err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		spec, err := userservice.Load(e.specPath("web"))
		must.NoErr(t, err)
		if spec.WithJobs != step.wantJobs || spec.Auth != "bearer" || spec.Port != 18181 {
			t.Fatalf("%s: jobs=%v auth=%s port=%d", step.name, spec.WithJobs, spec.Auth, spec.Port)
		}
		if !slices.Contains(spec.Secrets, "TERM_LLM_JOBS_TOKEN") {
			t.Fatalf("%s: lost stored credentials: %v", step.name, spec.Secrets)
		}
		if runtime.GOOS != "linux" || os.Getuid() == 0 {
			continue // The runner uses the host credential store and refuses root.
		}
		must.NoErr(t, a.runUserService(cmd, "web", e.specPath("web")))
		want := []string{spec.Binary, "serve", "web"}
		if step.wantJobs {
			want = append(want, "jobs")
		}
		if want = append(want, spec.Args...); !slices.Equal(launched, want) {
			t.Fatalf("%s: launched %v, want %v", step.name, launched, want)
		}
	}
}

func TestServiceWithJobsRejectsIncompatibleLaunch(t *testing.T) {
	for _, tc := range []struct {
		name, kind string
		args       []string
		want       string
	}{
		{"hub", "hub", []string{"--auth", "bearer"}, "only available for the web"},
		{"default passkey", "web", nil, "bearer"},
		{"explicit passkey", "web", []string{"--auth", "passkey"}, "bearer"},
		{"no auth", "web", []string{"--auth", "none"}, "bearer"},
		{"external routing", "web", []string{"--auth", "bearer", "--jobs-server=http://127.0.0.1:9000"}, "--jobs-server"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := testApp().parseServiceLaunch(tc.kind, tc.args, true); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
			must.NoErr(t, must.ErrOf(testApp().parseServiceLaunch(tc.kind, tc.args, false)))
		})
	}
}

func TestServiceWithJobsPreviewAndStatus(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		e, spec := statusFixture(t, "linux")
		spec.WithJobs = enabled
		saveStatusFixture(t, e, spec, true)
		want := "disabled (configured; launches serve web)\n"
		if enabled {
			want = "enabled (configured; launches serve web jobs)\n"
		}
		cmd := &cli.Command{}
		cmd.SetContext(t.Context())
		var preview, status bytes.Buffer
		cmd.SetOut(&preview)
		must.NoErr(t, printServiceDryRun(cmd, e, "web", spec, e.specPath("web"), false))
		cmd.SetOut(&status)
		must.NoErr(t, showUserService(cmd, e, "web"))
		if !strings.Contains(preview.String(), "\nJobs: "+want) || !strings.Contains(status.String(), "\n  jobs: "+want) {
			t.Fatalf("jobs=%v\npreview:\n%s\nstatus:\n%s", enabled, &preview, &status)
		}
		if entry := inspectServiceStatus(context.Background(), e, "web"); entry.WithJobs != enabled || entry.Running {
			t.Fatalf("jobs=%v JSON status = %+v", enabled, entry)
		}
	}
}

func TestServiceWithJobsRefusesOwnedDatabase(t *testing.T) {
	for _, existing := range []bool{false, true} {
		home := isolatedServiceHome(t)
		config := filepath.Join(home, "config")
		e := serviceEnvironment{root: filepath.Join(config, "term-llm", "services"), home: home, native: userservice.Native{OS: "linux", Home: home, ConfigHome: config, UID: 501}}
		install := func(opts InstallOptions, args ...string) error {
			cmd := &cli.Command{}
			cmd.SetContext(t.Context())
			cmd.SetOut(&bytes.Buffer{})
			cmd.SetErr(&bytes.Buffer{})
			opts.NoStart, opts.Custom = true, args != nil
			return testApp().installInEnvironment(cmd, e, "web", args, opts)
		}
		bearer := []string{"--auth", "bearer"}
		data := filepath.Join(home, "data")
		if existing {
			must.NoErr(t, install(InstallOptions{}, bearer...))
			// A reinstall must use the recorded data directory, not this shell's.
			t.Setenv("XDG_DATA_HOME", filepath.Join(home, "other"))
		}
		before, _ := os.ReadFile(e.specPath("web"))
		lock := filepath.Join(data, "term-llm", "jobs_v2.db.owner.lock")
		must.NoErr(t, os.MkdirAll(filepath.Dir(lock), 0o700))
		unlock, err := filelock.TryLock(lock)
		must.NoErr(t, err)

		if err := install(InstallOptions{WithJobs: jobsChoice(true)}, bearer...); !errors.Is(err, filelock.ErrContended) {
			t.Fatalf("existing=%v: error = %v, want contended owner", existing, err)
		}
		if after, _ := os.ReadFile(e.specPath("web")); !bytes.Equal(before, after) {
			t.Fatalf("existing=%v: refused install saved a specification", existing)
		}

		must.NoErr(t, unlock())
		must.NoErr(t, os.Remove(lock))
		must.NoErr(t, install(InstallOptions{WithJobs: jobsChoice(true)}, bearer...))
		if _, err := os.Stat(lock); !os.IsNotExist(err) {
			t.Fatalf("existing=%v: preflight created the owner lock: %v", existing, err)
		}

		// Once enabled, the managed service itself holds the lock.
		unlock, err = filelock.TryLock(lock)
		must.NoErr(t, err)
		must.NoErr(t, install(InstallOptions{}))
		must.NoErr(t, install(InstallOptions{WithJobs: jobsChoice(false)}))
		must.NoErr(t, unlock())
	}
}

func TestServiceWithJobsRefreshEnvRefusesOwnedDatabase(t *testing.T) {
	e, _ := statusFixture(t, "linux")
	cmd := &cli.Command{}
	cmd.SetContext(t.Context())
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	a := testApp()
	opts := InstallOptions{NoStart: true, Custom: true, WithJobs: jobsChoice(true)}
	must.NoErr(t, a.installInEnvironment(cmd, e, "web", []string{"--auth", "bearer"}, opts))
	before, err := os.ReadFile(e.specPath("web"))
	must.NoErr(t, err)

	// Refreshing the environment moves Jobs to a different scheduler's database.
	data := filepath.Join(e.home, "other")
	t.Setenv("XDG_DATA_HOME", data)
	lock := filepath.Join(data, "term-llm", "jobs_v2.db.owner.lock")
	must.NoErr(t, os.MkdirAll(filepath.Dir(lock), 0o700))
	unlock, err := filelock.TryLock(lock)
	must.NoErr(t, err)
	t.Cleanup(func() { must.NoErr(t, unlock()) })

	err = a.installInEnvironment(cmd, e, "web", nil, InstallOptions{NoStart: true, RefreshEnv: true})
	if !errors.Is(err, filelock.ErrContended) {
		t.Fatalf("--refresh-env error = %v, want contended owner", err)
	}
	after, err := os.ReadFile(e.specPath("web"))
	must.NoErr(t, err)
	if !bytes.Equal(before, after) {
		t.Fatal("refused --refresh-env changed the saved specification")
	}
}

func TestServiceWithJobsRefusesImplicitOtherBinary(t *testing.T) {
	home := isolatedServiceHome(t)
	other := filepath.Join(home, "older-term-llm")
	must.NoErr(t, os.WriteFile(other, []byte("#!/bin/sh\n"), 0o700))
	self, err := os.Executable()
	must.NoErr(t, err)
	link := filepath.Join(home, "linked-term-llm")
	must.NoErr(t, os.Symlink(self, link))
	e := serviceEnvironment{home: home}
	for _, tc := range []struct {
		name, recorded, binary string
		wasOn                  bool
		choice                 *bool
		refused                bool
	}{
		{name: "implicit other executable", recorded: other, choice: jobsChoice(true), refused: true},
		{name: "explicit executable", recorded: other, binary: other, choice: jobsChoice(true)},
		{name: "same file through a link", recorded: link, choice: jobsChoice(true)},
		{name: "already enabled", recorded: other, wasOn: true},
		{name: "disable", recorded: other, wasOn: true, choice: jobsChoice(false)},
		{name: "Jobs off", recorded: other},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := &userservice.Spec{Kind: "web", Binary: tc.recorded, Directory: home, WithJobs: tc.wasOn}
			_, err := testApp().buildServiceInstallSpec(e, "web", []string{"--auth", "bearer"}, InstallOptions{Binary: tc.binary, WithJobs: tc.choice}, old)
			if tc.refused {
				if err == nil || !strings.Contains(err.Error(), "--binary") {
					t.Fatalf("error = %v, want --binary guidance", err)
				}
				return
			}
			must.NoErr(t, err)
		})
	}
}
