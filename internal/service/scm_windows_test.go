package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"golang.org/x/sys/windows/svc"
)

func TestServiceShutdown(t *testing.T) {
	for _, command := range []svc.Cmd{svc.Stop, svc.Shutdown} {
		controls := make(chan svc.ChangeRequest, 2)
		changes := make(chan svc.Status, 4)
		ended := make(chan uint32, 1)
		cleaned := make(chan struct{})
		run := handler(func(ctx context.Context) error {
			<-ctx.Done()
			close(cleaned)
			return ctx.Err()
		})
		go func() {
			_, code := run.Execute(nil, controls, changes)
			ended <- code
		}()
		controls <- svc.ChangeRequest{Cmd: svc.Interrogate}
		controls <- svc.ChangeRequest{Cmd: command}
		select {
		case code := <-ended:
			if code != 0 {
				t.Fatalf("graceful exit reported failure %d", code)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("service failed to stop")
		}
		select {
		case <-cleaned:
		default:
			t.Fatal("did not await cleanup")
		}
		for _, state := range []svc.State{svc.StartPending, svc.Running, svc.Running, svc.StopPending} {
			select {
			case status := <-changes:
				if status.State != state {
					t.Fatalf("expected %d, got %d", state, status.State)
				}
			default:
				t.Fatalf("missing SCM notification %d", state)
			}
		}
	}
}

func TestServiceStartupError(t *testing.T) {
	run := handler(func(context.Context) error { return errors.New("configuration unavailable") })
	if _, code := run.Execute(nil, nil, make(chan svc.Status, 2)); code == 0 {
		t.Fatal("server startup failure not reported to SCM")
	}
}
