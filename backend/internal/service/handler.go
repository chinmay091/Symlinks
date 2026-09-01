package service

import (
	"context"
	"log"

	"golang.org/x/sys/windows/svc"
)

const ServiceName = "symlinks"

// symlinksService implements svc.Handler. It wraps the daemon's main
// logic so the same binary works as both a foreground process and a
// Windows Service.
type symlinksService struct {
	// RunFunc is the daemon's main logic. It receives a context that
	// is cancelled when the service is stopped.
	RunFunc func(ctx context.Context)
	Logger  *log.Logger
}

// Execute implements svc.Handler. It is called by the Windows Service
// Control Manager (SCM) when the service is started.
//
// Flow:
//  1. Report StartPending → start daemon in goroutine → report Running
//  2. Block on ChangeRequest channel from SCM
//  3. On Stop/Shutdown: cancel context → daemon drains → report StopPending → return
func (s *symlinksService) Execute(args []string, r <-chan svc.ChangeRequest, changes chan<- svc.Status) (svcSpecificEC bool, errno uint32) {
	changes <- svc.Status{State: svc.StartPending}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Run the daemon in a goroutine
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.RunFunc(ctx)
	}()

	changes <- svc.Status{
		State:   svc.Running,
		Accepts: svc.AcceptStop | svc.AcceptShutdown,
	}
	s.Logger.Println("service running")

	// Wait for SCM commands or daemon exit
	for {
		select {
		case c := <-r:
			switch c.Cmd {
			case svc.Stop, svc.Shutdown:
				s.Logger.Println("service stop requested by SCM")
				changes <- svc.Status{State: svc.StopPending}
				cancel()
				<-done // wait for daemon to drain
				return
			case svc.Interrogate:
				changes <- c.CurrentStatus
			}
		case <-done:
			// Daemon exited on its own
			return
		}
	}
}

// RunAsService starts the process as a Windows Service.
// This is called when the binary is launched by the SCM
// (detected via svc.IsWindowsService).
func RunAsService(runFunc func(ctx context.Context), logger *log.Logger) error {
	logger.Println("starting as Windows Service")
	return svc.Run(ServiceName, &symlinksService{
		RunFunc: runFunc,
		Logger:  logger,
	})
}

// IsWindowsService reports whether the process is running as a
// Windows Service.
func IsWindowsService() bool {
	is, err := svc.IsWindowsService()
	if err != nil {
		return false
	}
	return is
}
