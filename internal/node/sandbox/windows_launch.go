//go:build windows

package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"unsafe"
)

// Windows process-creation constants (winbase.h / processthreadsapi.h).
const (
	createUnicodeEnvironment                = 0x00000400
	createNewProcessGroup                   = 0x00000200
	createSuspended                         = 0x00000004
	extendedStartupInfoPresent              = 0x00080000
	startfUseStdHandles                     = 0x00000100
	procThreadAttributeSecurityCapabilities = 0x00020009
	procThreadAttributeHandleList           = 0x00020002
	tokenAssignPrimary                      = 0x0001
	tokenDuplicate                          = 0x0002
	tokenQuery                              = 0x0008
	tokenAdjustDefault                      = 0x0080
	tokenAdjustSessionID                    = 0x0100
	disableMaxPrivilege                     = 0x00000001
)

var (
	kernelbase = syscall.NewLazyDLL("kernelbase.dll")

	// CreateAppContainerToken lives in kernelbase.dll (not userenv.dll, despite the
	// profile APIs living there). Fall back to userenv on hosts where kernelbase
	// does not forward the export.
	procCreateAppContainerTokenKB = kernelbase.NewProc("CreateAppContainerToken")
	procCreateAppContainerTokenUE = userenv.NewProc("CreateAppContainerToken")
	procCreateRestrictedToken     = advapi32.NewProc("CreateRestrictedToken")
	procConvertStringSidToSidW    = advapi32.NewProc("ConvertStringSidToSidW")
	procCreateProcessAsUserW      = advapi32.NewProc("CreateProcessAsUserW")
	procCreateProcessW            = kernel32.NewProc("CreateProcessW")

	procInitializeProcThreadAttributeList = kernel32.NewProc("InitializeProcThreadAttributeList")
	procUpdateProcThreadAttribute         = kernel32.NewProc("UpdateProcThreadAttribute")
	procDeleteProcThreadAttributeList     = kernel32.NewProc("DeleteProcThreadAttributeList")
	procTerminateProcess                  = kernel32.NewProc("TerminateProcess")
	procResumeThread                      = kernel32.NewProc("ResumeThread")
)

// sidAndAttributes mirrors SID_AND_ATTRIBUTES for SECURITY_CAPABILITIES.
type sidAndAttributes struct {
	Sid        *windowsSID
	Attributes uint32
}

// securityCapabilities mirrors SECURITY_CAPABILITIES. AppContainerSid is the
// package SID; CapabilityCount is zero because agent-mesh grants no network or
// device capabilities.
type securityCapabilities struct {
	AppContainerSid *windowsSID
	Capabilities    *sidAndAttributes
	CapabilityCount uint32
	Reserved        uint32
}

// startupInfoExW mirrors STARTUPINFOEXW. syscall.StartupInfo is the 104-byte
// STARTUPINFOW; the attribute list pointer follows it.
type startupInfoExW struct {
	StartupInfo             syscall.StartupInfo
	ProcThreadAttributeList uintptr
}

// runAppContainer starts spec inside the node's AppContainer profile, in a
// kill-on-close Job Object, with zero network capabilities.
func runAppContainer(ctx context.Context, cfg Config, spec CommandSpec) (*Result, error) {
	tempBase := strings.TrimSpace(cfg.TempDir)
	if tempBase == "" {
		tempBase = os.TempDir()
	}
	profileKey := strings.TrimSpace(cfg.WorktreeDir)
	if profileKey == "" {
		profileKey = tempBase
	}
	profile, err := AcquireAppContainerProfile(profileKey)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrAppContainerUnavailable, err)
	}
	defer ReleaseAppContainerProfile(profile)
	prep, err := DefaultCommandBuilder().BuildCommand(cfg, spec)
	if err != nil {
		return nil, err
	}

	tempDir := filepath.Join(tempBase, appContainerProfileName(profileKey))
	if err := os.MkdirAll(tempDir, 0o700); err != nil {
		return nil, fmt.Errorf("%w: create sandbox temp dir: %v", ErrAppContainerUnavailable, err)
	}
	if err := grantAppContainerPaths(ctx, cfg.WorktreeDir, tempDir, prep.Executable, profile.SID); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrAppContainerUnavailable, err)
	}

	runCtx := ctx
	var cancel context.CancelFunc
	if cfg.Timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, cfg.Timeout)
		defer cancel()
	}

	envBlock := EncodeEnvironmentBlock(buildWindowsSandboxEnv(cfg, spec, tempDir))
	commandLine := BuildWindowsCommandLine(prep.Args)

	stdinR, stdinW, err := createInheritablePipe()
	if err != nil {
		return nil, err
	}
	stdoutR, stdoutW, err := createInheritablePipe()
	if err != nil {
		closeHandle(stdinR)
		closeHandle(stdinW)
		return nil, err
	}
	stderrR, stderrW, err := createInheritablePipe()
	if err != nil {
		closeHandle(stdinR)
		closeHandle(stdinW)
		closeHandle(stdoutR)
		closeHandle(stdoutW)
		return nil, err
	}

	// Parent-side handles must never leak into the child (HANDLE_LIST already
	// restricts inheritance, but clear the bit as defense in depth).
	_ = syscall.SetHandleInformation(stdinW, syscall.HANDLE_FLAG_INHERIT, 0)
	_ = syscall.SetHandleInformation(stdoutR, syscall.HANDLE_FLAG_INHERIT, 0)
	_ = syscall.SetHandleInformation(stderrR, syscall.HANDLE_FLAG_INHERIT, 0)

	launch, err := createAppContainerProcess(prep.Executable, commandLine, prep.Dir, envBlock, profile.SID, stdinR, stdoutW, stderrW)
	closeHandle(stdinR)
	closeHandle(stdoutW)
	closeHandle(stderrW)
	if err != nil {
		closeHandle(stdinW)
		closeHandle(stdoutR)
		closeHandle(stderrR)
		return nil, fmt.Errorf("%w: %v", ErrAppContainerUnavailable, err)
	}
	defer launch.release()

	stdout := newLimitedBuffer(cfg.MaxOutputBytes)
	stderr := newLimitedBuffer(cfg.MaxOutputBytes)

	stdoutFile := os.NewFile(uintptr(stdoutR), "stdout")
	stderrFile := os.NewFile(uintptr(stderrR), "stderr")
	stdinFile := os.NewFile(uintptr(stdinW), "stdin")

	var copies sync.WaitGroup
	copies.Add(2)
	go func() {
		defer copies.Done()
		_, _ = io.Copy(stdout, stdoutFile)
		_ = stdoutFile.Close()
	}()
	go func() {
		defer copies.Done()
		_, _ = io.Copy(stderr, stderrFile)
		_ = stderrFile.Close()
	}()
	if spec.Stdin != nil {
		go func() {
			_, _ = io.Copy(stdinFile, spec.Stdin)
			_ = stdinFile.Close()
		}()
	} else {
		_ = stdinFile.Close()
	}

	timedOut, killed, exitCode := waitAppContainerProcess(runCtx, launch)
	// The direct child is gone. Close the Job Object now so any lingering
	// descendant is terminated and cannot keep the stdout/stderr pipes open
	// (which would block the copy goroutines below).
	launch.closeJob()
	copies.Wait()

	res := &Result{
		ExitCode: exitCode,
		Stdout:   stdout.Bytes(),
		Stderr:   stderr.Bytes(),
		TimedOut: timedOut,
		Killed:   killed,
	}
	if killed {
		return res, runCtx.Err()
	}
	return res, nil
}

// createInheritablePipe creates a duplex pipe pair where the child end is
// inheritable and the parent end is not.
func createInheritablePipe() (readHandle, writeHandle syscall.Handle, err error) {
	sa := &syscall.SecurityAttributes{
		Length:        uint32(unsafe.Sizeof(syscall.SecurityAttributes{})),
		InheritHandle: 1,
	}
	if err := syscall.CreatePipe(&readHandle, &writeHandle, sa, 0); err != nil {
		return 0, 0, fmt.Errorf("sandbox: CreatePipe: %w", err)
	}
	return readHandle, writeHandle, nil
}

func closeHandle(h syscall.Handle) {
	if h != 0 {
		_ = syscall.CloseHandle(h)
	}
}

func deleteAttributeList(list *byte) {
	if list == nil {
		return
	}
	if err := procDeleteProcThreadAttributeList.Find(); err != nil {
		return
	}
	_, _, _ = procDeleteProcThreadAttributeList.Call(uintptr(unsafe.Pointer(list)))
}

func terminateProcess(process syscall.Handle) {
	if process == 0 {
		return
	}
	if err := procTerminateProcess.Find(); err != nil {
		return
	}
	_, _, _ = procTerminateProcess.Call(uintptr(process), 1)
}

// grantAppContainerPaths grants the AppContainer SID write access to the
// worktree and temp directory and read/execute access to the executable's
// directory (when it lives outside SystemRoot). No other host resources are
// granted.
func grantAppContainerPaths(ctx context.Context, worktree, tempDir, executable, sid string) error {
	type grant struct {
		path     string
		readOnly bool
	}
	grants := make([]grant, 0, 3)
	if strings.TrimSpace(worktree) != "" {
		grants = append(grants, grant{path: worktree})
	}
	if strings.TrimSpace(tempDir) != "" {
		grants = append(grants, grant{path: tempDir})
	}
	if exeDir := filepath.Dir(executable); exeDir != "" {
		sysRoot := strings.TrimSpace(os.Getenv("SystemRoot"))
		if sysRoot == "" || !strings.HasPrefix(strings.ToLower(exeDir), strings.ToLower(sysRoot)) {
			grants = append(grants, grant{path: exeDir, readOnly: true})
		}
	}
	seen := make(map[string]struct{}, len(grants))
	for _, g := range grants {
		abs, err := filepath.Abs(g.path)
		if err != nil {
			return fmt.Errorf("sandbox: resolve grant path: %w", err)
		}
		key := strings.ToLower(abs)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		if err := GrantAppContainerPathAccess(ctx, abs, sid, g.readOnly); err != nil {
			return err
		}
	}
	return nil
}

// createAppContainerProcess builds the security-capabilities attribute list and
// launches the child. It prefers CreateProcessAsUser with an AppContainer or
// restricted token and falls back to CreateProcess with the same
// SECURITY_CAPABILITIES attribute (the attribute alone creates the container).
func createAppContainerProcess(executable, commandLine, workDir string, envBlock []uint16, profileSID string, stdinR, stdoutW, stderrW syscall.Handle) (*appContainerLaunch, error) {
	if err := procCreateProcessAsUserW.Find(); err != nil {
		return nil, fmt.Errorf("sandbox: CreateProcessAsUserW unavailable: %w", err)
	}
	if err := procCreateProcessW.Find(); err != nil {
		return nil, fmt.Errorf("sandbox: CreateProcessW unavailable: %w", err)
	}
	appSID, err := sidFromString(profileSID)
	if err != nil {
		return nil, err
	}
	launch := &appContainerLaunch{sid: appSID}

	launch.token = createRestrictedLaunchToken(appSID)

	attrBuf, sc, handles, err := buildSecurityCapabilitiesAttributes(appSID, []syscall.Handle{stdinR, stdoutW, stderrW})
	if err != nil {
		launch.release()
		return nil, err
	}
	launch.attributeList = attrBuf
	launch.securityCaps = sc
	launch.inheritedHandles = handles

	exePtr, err := syscall.UTF16PtrFromString(executable)
	if err != nil {
		launch.release()
		return nil, err
	}
	cmdPtr, err := syscall.UTF16PtrFromString(commandLine)
	if err != nil {
		launch.release()
		return nil, err
	}
	var dirPtr *uint16
	if strings.TrimSpace(workDir) != "" {
		dirPtr, err = syscall.UTF16PtrFromString(workDir)
		if err != nil {
			launch.release()
			return nil, err
		}
	}

	si := &startupInfoExW{}
	si.StartupInfo.Cb = uint32(unsafe.Sizeof(startupInfoExW{}))
	si.StartupInfo.Flags = startfUseStdHandles
	si.StartupInfo.StdInput = stdinR
	si.StartupInfo.StdOutput = stdoutW
	si.StartupInfo.StdErr = stderrW
	si.ProcThreadAttributeList = uintptr(unsafe.Pointer(&attrBuf[0]))

	flags := uintptr(extendedStartupInfoPresent | createUnicodeEnvironment | createNewProcessGroup | createSuspended)
	var envPtr uintptr
	if len(envBlock) > 0 {
		envPtr = uintptr(unsafe.Pointer(&envBlock[0]))
	}

	var pi syscall.ProcessInformation
	var callErr error
	if launch.token != 0 {
		ok, _, procErr := procCreateProcessAsUserW.Call(
			uintptr(launch.token),
			uintptr(unsafe.Pointer(exePtr)),
			uintptr(unsafe.Pointer(cmdPtr)),
			0, 0, 1, flags, envPtr,
			uintptr(unsafe.Pointer(dirPtr)),
			uintptr(unsafe.Pointer(si)),
			uintptr(unsafe.Pointer(&pi)),
		)
		if ok != 0 {
			if err := launch.adopt(pi); err != nil {
				terminateProcess(pi.Process)
				launch.release()
				return nil, err
			}
			keepProcessMemoryAlive(exePtr, cmdPtr, dirPtr, si, envBlock, attrBuf, sc)
			return launch, nil
		}
		callErr = windowsCallError(procErr)
	}
	ok, _, procErr := procCreateProcessW.Call(
		uintptr(unsafe.Pointer(exePtr)),
		uintptr(unsafe.Pointer(cmdPtr)),
		0, 0, 1, flags, envPtr,
		uintptr(unsafe.Pointer(dirPtr)),
		uintptr(unsafe.Pointer(si)),
		uintptr(unsafe.Pointer(&pi)),
	)
	if ok == 0 {
		launch.release()
		if callErr != nil {
			return nil, fmt.Errorf("sandbox: AppContainer process creation failed: %v (CreateProcess: %v)", callErr, windowsCallError(procErr))
		}
		return nil, fmt.Errorf("sandbox: CreateProcess in AppContainer failed: %w", windowsCallError(procErr))
	}
	if err := launch.adopt(pi); err != nil {
		terminateProcess(pi.Process)
		launch.release()
		return nil, err
	}
	keepProcessMemoryAlive(exePtr, cmdPtr, dirPtr, si, envBlock, attrBuf, sc)
	return launch, nil
}

// keepProcessMemoryAlive pins memory referenced by raw syscall arguments until
// after CreateProcess returns.
func keepProcessMemoryAlive(exePtr, cmdPtr, dirPtr *uint16, si *startupInfoExW, envBlock []uint16, attrBuf []byte, sc *securityCapabilities) {
	runtime.KeepAlive(exePtr)
	runtime.KeepAlive(cmdPtr)
	runtime.KeepAlive(dirPtr)
	runtime.KeepAlive(si)
	runtime.KeepAlive(envBlock)
	runtime.KeepAlive(attrBuf)
	runtime.KeepAlive(sc)
}

func buildSecurityCapabilitiesAttributes(sid *windowsSID, inherited []syscall.Handle) ([]byte, *securityCapabilities, []syscall.Handle, error) {
	if err := procInitializeProcThreadAttributeList.Find(); err != nil {
		return nil, nil, nil, fmt.Errorf("sandbox: InitializeProcThreadAttributeList unavailable: %w", err)
	}
	if err := procUpdateProcThreadAttribute.Find(); err != nil {
		return nil, nil, nil, fmt.Errorf("sandbox: UpdateProcThreadAttribute unavailable: %w", err)
	}
	attributeCount := uintptr(1)
	if len(inherited) > 0 {
		attributeCount++
	}
	var size uintptr
	// The documented size query fails with ERROR_INSUFFICIENT_BUFFER.
	_, _, _ = procInitializeProcThreadAttributeList.Call(0, attributeCount, 0, uintptr(unsafe.Pointer(&size)))
	if size == 0 {
		if err := procInitializeProcThreadAttributeList.Find(); err != nil {
			return nil, nil, nil, fmt.Errorf("sandbox: InitializeProcThreadAttributeList unavailable: %w", err)
		}
		return nil, nil, nil, errors.New("sandbox: InitializeProcThreadAttributeList returned an empty size")
	}
	buf := make([]byte, size)
	ok, _, callErr := procInitializeProcThreadAttributeList.Call(
		uintptr(unsafe.Pointer(&buf[0])),
		attributeCount,
		0,
		uintptr(unsafe.Pointer(&size)),
	)
	if ok == 0 {
		return nil, nil, nil, fmt.Errorf("sandbox: InitializeProcThreadAttributeList: %w", windowsCallError(callErr))
	}

	sc := &securityCapabilities{AppContainerSid: sid}
	ok, _, callErr = procUpdateProcThreadAttribute.Call(
		uintptr(unsafe.Pointer(&buf[0])),
		0,
		procThreadAttributeSecurityCapabilities,
		uintptr(unsafe.Pointer(sc)),
		unsafe.Sizeof(*sc),
		0, 0,
	)
	if ok == 0 {
		deleteAttributeList(&buf[0])
		return nil, nil, nil, fmt.Errorf("sandbox: UpdateProcThreadAttribute(SECURITY_CAPABILITIES): %w", windowsCallError(callErr))
	}
	if len(inherited) > 0 {
		ok, _, callErr = procUpdateProcThreadAttribute.Call(
			uintptr(unsafe.Pointer(&buf[0])),
			0,
			procThreadAttributeHandleList,
			uintptr(unsafe.Pointer(&inherited[0])),
			uintptr(len(inherited))*unsafe.Sizeof(inherited[0]),
			0, 0,
		)
		if ok == 0 {
			deleteAttributeList(&buf[0])
			return nil, nil, nil, fmt.Errorf("sandbox: UpdateProcThreadAttribute(HANDLE_LIST): %w", windowsCallError(callErr))
		}
	}
	return buf, sc, inherited, nil
}

// createRestrictedLaunchToken derives a lowbox (AppContainer) token from the
// current process token. If CreateAppContainerToken is unavailable or fails, it
// falls back to CreateRestrictedToken; the SECURITY_CAPABILITIES attribute still
// creates the container. A zero token means "use CreateProcess".
func createRestrictedLaunchToken(appSID *windowsSID) syscall.Token {
	base, err := currentProcessToken()
	if err != nil {
		return 0
	}
	defer func() { _ = base.Close() }()

	if token, tokErr := createAppContainerToken(base, appSID); tokErr == nil {
		return token
	}
	if token, tokErr := createRestrictedToken(base); tokErr == nil {
		return token
	}
	return 0
}

func currentProcessToken() (syscall.Token, error) {
	process, err := syscall.GetCurrentProcess()
	if err != nil {
		return 0, err
	}
	var token syscall.Token
	if err := syscall.OpenProcessToken(process,
		tokenAssignPrimary|tokenDuplicate|tokenQuery|tokenAdjustDefault|tokenAdjustSessionID,
		&token); err != nil {
		return 0, fmt.Errorf("sandbox: OpenProcessToken: %w", err)
	}
	return token, nil
}

func createAppContainerToken(base syscall.Token, appSID *windowsSID) (syscall.Token, error) {
	sc := securityCapabilities{AppContainerSid: appSID}
	var token syscall.Token
	call := func(proc *syscall.LazyProc) (bool, error) {
		if err := proc.Find(); err != nil {
			return false, err
		}
		ok, _, callErr := proc.Call(
			uintptr(base),
			uintptr(unsafe.Pointer(&sc)),
			uintptr(unsafe.Pointer(&token)),
		)
		if ok == 0 {
			return false, windowsCallError(callErr)
		}
		return true, nil
	}
	ok, err := call(procCreateAppContainerTokenKB)
	if !ok {
		if fallbackOK, fallbackErr := call(procCreateAppContainerTokenUE); fallbackOK {
			return token, nil
		} else if err == nil {
			err = fallbackErr
		}
		return 0, err
	}
	return token, nil
}

func createRestrictedToken(base syscall.Token) (syscall.Token, error) {
	if err := procCreateRestrictedToken.Find(); err != nil {
		return 0, err
	}
	var token syscall.Token
	ok, _, callErr := procCreateRestrictedToken.Call(
		uintptr(base),
		disableMaxPrivilege,
		0, 0,
		0, 0,
		0, 0,
		uintptr(unsafe.Pointer(&token)),
	)
	if ok == 0 {
		return 0, windowsCallError(callErr)
	}
	return token, nil
}

func sidFromString(sid string) (*windowsSID, error) {
	if err := procConvertStringSidToSidW.Find(); err != nil {
		return nil, fmt.Errorf("sandbox: ConvertStringSidToSidW unavailable: %w", err)
	}
	ptr, err := syscall.UTF16PtrFromString(strings.TrimSpace(sid))
	if err != nil {
		return nil, err
	}
	var out *windowsSID
	ok, _, callErr := procConvertStringSidToSidW.Call(uintptr(unsafe.Pointer(ptr)), uintptr(unsafe.Pointer(&out)))
	if ok == 0 {
		return nil, fmt.Errorf("sandbox: ConvertStringSidToSidW(%q): %w", sid, windowsCallError(callErr))
	}
	return out, nil
}

// appContainerLaunch owns the handles and memory referenced by the created
// process until it exits.
type appContainerLaunch struct {
	process          syscall.Handle
	thread           syscall.Handle
	pid              uint32
	job              *jobObject
	token            syscall.Token
	sid              *windowsSID
	attributeList    []byte
	securityCaps     *securityCapabilities
	inheritedHandles []syscall.Handle
}

func (l *appContainerLaunch) adopt(pi syscall.ProcessInformation) error {
	l.process = pi.Process
	l.thread = pi.Thread
	l.pid = pi.ProcessId
	job, err := newKillOnCloseJobObject()
	if err != nil {
		return fmt.Errorf("sandbox: create containment job object: %w", err)
	}
	if err := job.assignPID(int(pi.ProcessId)); err != nil {
		_ = job.close()
		return fmt.Errorf("sandbox: assign suspended process to job object: %w", err)
	}
	l.job = job
	// The process was created suspended so it cannot spawn descendants before it
	// is inside the Job Object. Only now is it safe to let it run.
	if err := resumeThread(l.thread); err != nil {
		return err
	}
	return nil
}

// resumeThread releases the primary thread of a CREATE_SUSPENDED process.
func resumeThread(thread syscall.Handle) error {
	if thread == 0 {
		return errors.New("sandbox: suspended process has no primary thread")
	}
	if err := procResumeThread.Find(); err != nil {
		return fmt.Errorf("sandbox: ResumeThread unavailable: %w", err)
	}
	r1, _, callErr := procResumeThread.Call(uintptr(thread))
	if int32(uint32(r1)) == -1 {
		return fmt.Errorf("sandbox: ResumeThread: %w", windowsCallError(callErr))
	}
	return nil
}

// closeJob terminates the containment tree (KILL_ON_JOB_CLOSE) and releases the
// handle. It is idempotent.
func (l *appContainerLaunch) closeJob() {
	if l == nil || l.job == nil {
		return
	}
	_ = l.job.close()
	l.job = nil
}

func (l *appContainerLaunch) release() {
	if l == nil {
		return
	}
	l.closeJob()
	if l.process != 0 {
		_ = syscall.CloseHandle(l.process)
		l.process = 0
	}
	if l.thread != 0 {
		_ = syscall.CloseHandle(l.thread)
		l.thread = 0
	}
	if l.token != 0 {
		_ = l.token.Close()
		l.token = 0
	}
	if l.attributeList != nil {
		deleteAttributeList(&l.attributeList[0])
		l.attributeList = nil
	}
	if l.sid != nil {
		freeLocalSID(l.sid)
		l.sid = nil
	}
	l.securityCaps = nil
	l.inheritedHandles = nil
}

// waitAppContainerProcess waits for exit, honoring context cancellation by
// terminating the Job Object (then the direct process as a backstop).
func waitAppContainerProcess(ctx context.Context, l *appContainerLaunch) (timedOut, killed bool, exitCode int) {
	done := make(chan struct{})
	go func() {
		_, _ = syscall.WaitForSingleObject(l.process, syscall.INFINITE)
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		timedOut = errors.Is(ctx.Err(), context.DeadlineExceeded)
		killed = true
		if l.job != nil {
			_ = l.job.terminate()
		}
		if l.process != 0 {
			terminateProcess(l.process)
		}
		<-done
	}
	var code uint32
	if err := syscall.GetExitCodeProcess(l.process, &code); err == nil {
		exitCode = int(code)
	}
	return timedOut, killed, exitCode
}

// buildWindowsSandboxEnv adapts the cross-platform sanitized environment to
// Windows: it adds SystemRoot, a System32 PATH and AppContainer-accessible
// TEMP/TMP locations, and never inherits the host environment.
func buildWindowsSandboxEnv(cfg Config, spec CommandSpec, tempDir string) []string {
	merged := make(map[string]string)
	for _, kv := range BuildSanitizedEnv(cfg, spec) {
		if idx := strings.IndexByte(kv, '='); idx > 0 {
			merged[kv[:idx]] = kv[idx+1:]
		}
	}
	sysRoot := strings.TrimSpace(os.Getenv("SystemRoot"))
	if sysRoot == "" {
		sysRoot = `C:\Windows`
	}
	merged["SystemRoot"] = sysRoot
	merged["windir"] = sysRoot
	merged["PATH"] = filepath.Join(sysRoot, "System32") + ";" + sysRoot
	if explicit, ok := explicitEnvValue(cfg, spec, "PATH"); ok {
		merged["PATH"] = explicit
	}
	merged["TEMP"] = tempDir
	merged["TMP"] = tempDir
	merged["TMPDIR"] = tempDir
	keys := make([]string, 0, len(merged))
	for k := range merged {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+merged[k])
	}
	return out
}

func explicitEnvValue(cfg Config, spec CommandSpec, key string) (string, bool) {
	if v, ok := spec.Env[key]; ok && v != "" {
		return v, true
	}
	if v, ok := cfg.Env[key]; ok && v != "" {
		return v, true
	}
	return "", false
}
