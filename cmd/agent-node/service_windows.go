//go:build windows

package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"golang.org/x/sys/windows/svc"
)

const defaultWindowsServiceName = "agent-mesh-node"

// maybeRunWindowsService handles the --run-service entry path used by the
// Service Control Manager. It returns handled=false for ordinary console runs,
// so SCM is never required outside service mode.
func maybeRunWindowsService(args []string) (handled bool, exitCode int) {
	serviceArgs, serviceName, run := extractWindowsServiceArgs(args)
	if !run {
		return false, 0
	}
	handler := &nodeWindowsService{args: serviceArgs}
	if err := svc.Run(serviceName, handler); err != nil {
		fmt.Fprintf(os.Stderr, "error: run Windows service %s: %v\n", serviceName, err)
		return true, 1
	}
	return true, handler.exitCode
}

// extractWindowsServiceArgs removes --run-service and --service-name from the
// argument list so the remaining flags are exactly what LoadConfig expects.
func extractWindowsServiceArgs(args []string) (rest []string, serviceName string, run bool) {
	serviceName = defaultWindowsServiceName
	rest = make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--run-service" || arg == "-run-service":
			run = true
		case strings.HasPrefix(arg, "--service-name=") || strings.HasPrefix(arg, "-service-name="):
			if idx := strings.IndexByte(arg, '='); idx >= 0 {
				serviceName = strings.TrimSpace(arg[idx+1:])
			}
		case arg == "--service-name" || arg == "-service-name":
			if i+1 < len(args) {
				i++
				serviceName = strings.TrimSpace(args[i])
			}
		default:
			rest = append(rest, arg)
		}
	}
	if serviceName == "" {
		serviceName = defaultWindowsServiceName
	}
	return rest, serviceName, run
}

// nodeWindowsService bridges the SCM control channel to the normal agent-node
// run loop. A service start executes one turn (the node is a one-shot worker);
// crashes are surfaced through the service exit code so SCM recovery can retry.
type nodeWindowsService struct {
	args     []string
	exitCode int
}

func (s *nodeWindowsService) Execute(_ []string, requests <-chan svc.ChangeRequest, status chan<- svc.Status) (bool, uint32) {
	status <- svc.Status{State: svc.StartPending}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan int, 1)
	go func() {
		done <- run(ctx, s.args, os.Stderr)
	}()
	status <- svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
	for {
		select {
		case code := <-done:
			s.exitCode = code
			status <- svc.Status{State: svc.StopPending}
			return false, uint32(code)
		case change := <-requests:
			switch change.Cmd {
			case svc.Interrogate:
				status <- change.CurrentStatus
			case svc.Stop, svc.Shutdown:
				status <- svc.Status{State: svc.StopPending, WaitHint: 30000}
				cancel()
				select {
				case code := <-done:
					s.exitCode = code
					return false, uint32(code)
				case <-time.After(30 * time.Second):
					s.exitCode = 1
					return false, 1
				}
			}
		}
	}
}
