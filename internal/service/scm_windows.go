package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

const serviceAccount = `NT SERVICE\` + name

func Dispatch(run func(context.Context) error) (bool, error) {
	handled, err := svc.IsWindowsService()
	if err != nil || !handled {
		return handled, err
	}
	return true, svc.Run(name, handler(run))
}

type handler func(context.Context) error

func (run handler) Execute(_ []string, controls <-chan svc.ChangeRequest, changes chan<- svc.Status) (bool, uint32) {
	changes <- svc.Status{State: svc.StartPending}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(ctx) }()
	current := svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
	changes <- current
	for {
		select {
		case err := <-done:
			if err != nil && !(ctx.Err() != nil && errors.Is(err, context.Canceled)) {
				return true, 1
			}
			return false, 0
		case r := <-controls:
			switch r.Cmd {
			case svc.Interrogate:
				changes <- current
			case svc.Stop, svc.Shutdown:
				current = svc.Status{State: svc.StopPending, WaitHint: 45000}
				changes <- current
				cancel()
			}
		}
	}
}

func manage(ctx context.Context, action string, user bool, exe, configPath string) (string, error) {
	if user {
		return "", errors.New("--user is only supported by systemd")
	}
	access := uint32(windows.SC_MANAGER_CONNECT)
	if action == "install" {
		access |= windows.SC_MANAGER_CREATE_SERVICE
	}
	h, err := windows.OpenSCManager(nil, nil, access)
	if err != nil {
		return "", err
	}
	m := mgr.Mgr{Handle: h}
	defer m.Disconnect()
	if action == "install" {
		// CreateService quotes the binary and each argument separately.
		s, err := m.CreateService(name, exe, mgr.Config{
			DisplayName: "VRChat Video Helper", StartType: mgr.StartAutomatic,
			ErrorControl: mgr.ErrorNormal, ServiceStartName: serviceAccount,
			SidType: windows.SERVICE_SID_TYPE_UNRESTRICTED,
		}, "serve", "--config", configPath)
		if err != nil {
			return "", err
		}
		return "installed", s.Close()
	}
	access = windows.SERVICE_QUERY_STATUS
	if action != "status" {
		access |= windows.SERVICE_QUERY_CONFIG
	}
	if action == "start" || action == "restart" {
		access |= windows.SERVICE_START
	}
	if action == "stop" || action == "restart" || action == "uninstall" {
		access |= windows.SERVICE_STOP
	}
	if action == "uninstall" {
		access |= windows.DELETE
	}
	h, err = windows.OpenService(m.Handle, windows.StringToUTF16Ptr(name), access)
	if action == "status" && errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
		return "not installed", nil
	}
	if err != nil {
		return "", err
	}
	s := mgr.Service{Handle: h, Name: name}
	defer s.Close()
	if action == "status" {
		st, err := s.Query()
		if err != nil {
			return "", err
		}
		if st.State == svc.Stopped && st.Win32ExitCode != 0 {
			return fmt.Sprintf("failed (Windows %d, service %d)", st.Win32ExitCode, st.ServiceSpecificExitCode), nil
		}
		return map[svc.State]string{svc.Stopped: "stopped", svc.StartPending: "starting", svc.Running: "running", svc.StopPending: "stopping", svc.Paused: "paused", svc.PausePending: "pausing", svc.ContinuePending: "resuming"}[st.State], nil
	}
	cfg, err := s.Config()
	if err != nil {
		return "", err
	}
	if !strings.EqualFold(cfg.ServiceStartName, serviceAccount) {
		return "", errors.New("refusing to change a service registered under another account")
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	if action != "start" {
		if err := transition(ctx, &s, svc.Stopped); err != nil {
			return "", err
		}
		if action == "uninstall" {
			return "uninstalled", s.Delete()
		}
		if action == "stop" {
			return "stopped", nil
		}
	}
	return "started", transition(ctx, &s, svc.Running)
}

// Start and Control acknowledge a request before the service reaches its target.
// A restart must not race the old server's data lock or live listeners.
func transition(ctx context.Context, s *mgr.Service, target svc.State) error {
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	sent := false
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		st, err := s.Query()
		if err != nil || st.State == target {
			return err
		}
		switch st.State {
		case svc.Stopped:
			if sent {
				return fmt.Errorf("service failed to start (Windows %d, service %d)", st.Win32ExitCode, st.ServiceSpecificExitCode)
			}
			err = s.Start()
			sent = true
		case svc.Running, svc.Paused:
			if target != svc.Stopped {
				return errors.New("service paused: use restart")
			}
			if !sent {
				_, err = s.Control(svc.Stop)
				sent = true
			}
		}
		if err != nil {
			return err
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
