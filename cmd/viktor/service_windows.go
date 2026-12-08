//go:build windows

package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	"golang.org/x/sys/windows/svc"
)

// syncdServiceName is the SCM name the installer registers
// (deploy/windows/install-syncd-service.ps1).
const syncdServiceName = "viktor-syncd"

// runService implements `viktor service`: run syncd under the Windows
// Service Control Manager (session 0, auto-start at boot, SCM restart on
// failure). LocalSystem is NOT the installing user's profile, so config,
// state and the file-scan root are pinned explicitly via flags -> env:
// config.DefaultPath honors VIKUNJA_CONFIG, platform.StateDir honors
// XDG_STATE_HOME (sharing the user's locks/cursors), the memory indexer
// honors VIKTOR_MEMORY_GIT_REPO (SCM starts processes with cwd=system32).
func runService(args []string) {
	fs := flag.NewFlagSet("service", flag.ContinueOnError)
	configPath := fs.String("config", "", "config file path (sets VIKUNJA_CONFIG); empty = platform default")
	stateHome := fs.String("state-home", "", "XDG_STATE_HOME override (share the installing user's state and locks)")
	repo := fs.String("repo", "", "memory file-scan root (sets VIKTOR_MEMORY_GIT_REPO)")
	logFile := fs.String("log-file", "", "log file path (a service has no console; without this flag logs are discarded)")
	logMaxMB := fs.Int("log-max-mb", 10, "max log file size in MiB before rotation (rotates to <log>.1; total usage ~2x)")
	debugStacks := fs.Bool("debug-stacks", false, "dump all goroutine stacks to the log every 30s (diagnosing hung ticks)")
	interval := fs.Duration("interval", 15*time.Minute, "delta tick interval")
	fullInterval := fs.Duration("full-interval", 24*time.Hour, "full rescan cadence")
	instance := fs.String("instance", "", "tracker instance name (default: config default)")
	if err := fs.Parse(args); err != nil {
		os.Exit(2)
	}

	if *configPath != "" {
		os.Setenv("VIKUNJA_CONFIG", *configPath)
	}
	if *stateHome != "" {
		os.Setenv("XDG_STATE_HOME", *stateHome)
	}
	if *repo != "" {
		os.Setenv("VIKTOR_MEMORY_GIT_REPO", *repo)
	}
	if *debugStacks {
		os.Setenv("VIKTOR_DEBUG_STACKS", "1")
	}

	// A service has no console: capture the tick JSON (stdout sink) and the
	// loop logger (stderr sink) into the log file. runSyncd builds its
	// logger from logErr after this point, so both streams land in the
	// file. The file rotates at -log-max-mb so logs never grow unbounded
	// (card #9).
	if *logFile != "" {
		f, err := newRotatingWriter(*logFile, int64(*logMaxMB)*1024*1024)
		if err != nil {
			fmt.Fprintf(os.Stderr, "open log file %q: %v\n", *logFile, err)
			os.Exit(1)
		}
		defer f.Close()
		logOut = f
		logErr = f
	}

	isService, err := svc.IsWindowsService()
	if err != nil {
		fmt.Fprintf(os.Stderr, "cannot determine service context: %v\n", err)
		os.Exit(1)
	}
	if !isService {
		fmt.Fprintln(os.Stderr, "the service subcommand must be started by the Windows Service Control Manager; use 'syncd' for console mode")
		os.Exit(2)
	}

	syncdArgs := []string{"-interval", interval.String(), "-full-interval", fullInterval.String()}
	if *instance != "" {
		syncdArgs = append(syncdArgs, "-instance", *instance)
	}
	s := &syncdService{run: func(ctx context.Context) error { return runSyncd(ctx, syncdArgs) }}
	if err := svc.Run(syncdServiceName, s); err != nil {
		fmt.Fprintf(os.Stderr, "service failed: %v\n", err)
		os.Exit(1)
	}
}

// syncdService implements svc.Handler around the syncd loop. run is
// injectable for tests.
type syncdService struct {
	run func(context.Context) error
}

func (s *syncdService) Execute(args []string, r <-chan svc.ChangeRequest, changes chan<- svc.Status) (bool, uint32) {
	const accepted = svc.AcceptStop | svc.AcceptShutdown
	changes <- svc.Status{State: svc.StartPending}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() { errCh <- s.run(ctx) }()

	// Startup grace: fatal startup errors (config, lock held) surface
	// fast; a healthy runSyncd enters the tick loop and never returns
	// until ctx cancellation. Non-zero exit lets SCM recovery restart.
	select {
	case err := <-errCh:
		return exitResult(err)
	case <-time.After(2 * time.Second):
	}

	changes <- svc.Status{State: svc.Running, Accepts: accepted}
	for {
		select {
		case err := <-errCh:
			return exitResult(err)
		case c := <-r:
			switch c.Cmd {
			case svc.Interrogate:
				changes <- c.CurrentStatus
			case svc.Stop, svc.Shutdown:
				changes <- svc.Status{State: svc.StopPending}
				cancel()
				select {
				case <-errCh:
				case <-time.After(30 * time.Second):
				}
				return false, 0
			}
		}
	}
}

// exitResult maps the loop's return to an SCM exit code: a graceful stop
// (ctx cancelled, nil error) exits 0 and does NOT trigger failure restart.
func exitResult(err error) (bool, uint32) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "viktor syncd:", err)
		return false, 1
	}
	return false, 0
}
