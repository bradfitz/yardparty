//go:build windows

// Package winsvc runs winrdp as a Windows service.
//
// The service runs as LocalSystem in session 0, which has no access to
// the interactive console's display. It therefore starts a helper
// process (winrdp itself, with the configured server flags) in the
// active console session, still running as SYSTEM so that it can capture
// and control the secure (Winlogon) desktop: the lock screen, UAC
// prompts and the logon screen. When the console session changes (log
// off, user switch) or the helper exits, the service starts a new helper.
package winsvc

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

// Name is the Windows service name.
const Name = "winrdp"

// StateDir is where the service keeps logs and state.
func StateDir() string {
	return filepath.Join(os.Getenv("ProgramData"), "winrdp")
}

// IsService reports whether the process is running as a Windows service.
func IsService() bool {
	ok, _ := svc.IsWindowsService()
	return ok
}

// Run runs the service. helperArgs are the winrdp server flags passed to
// each helper process.
func Run(helperArgs []string) error {
	if err := os.MkdirAll(StateDir(), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(StateDir(), "service.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err == nil {
		log.SetOutput(f)
	}
	log.Printf("service starting; helper args %q", helperArgs)
	return svc.Run(Name, &handler{helperArgs: helperArgs})
}

type handler struct {
	helperArgs []string
}

func (h *handler) Execute(args []string, reqs <-chan svc.ChangeRequest, status chan<- svc.Status) (bool, uint32) {
	status <- svc.Status{State: svc.StartPending}
	sup, err := newSupervisor(h.helperArgs)
	if err != nil {
		log.Printf("supervisor: %v", err)
		return true, 1
	}
	defer sup.close()
	status <- svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown | svc.AcceptSessionChange}

	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	sup.reconcile()
	for {
		select {
		case r := <-reqs:
			switch r.Cmd {
			case svc.Interrogate:
				status <- r.CurrentStatus
			case svc.Stop, svc.Shutdown:
				log.Printf("service stopping")
				status <- svc.Status{State: svc.StopPending}
				return false, 0
			case svc.SessionChange:
				log.Printf("session change event %d", r.EventType)
				sup.reconcile()
			}
		case <-tick.C:
			sup.reconcile()
		}
	}
}

// supervisor keeps one helper process running in the active console
// session.
type supervisor struct {
	exe        string
	helperArgs []string
	job        windows.Handle

	proc       windows.Handle // current helper, or 0
	session    uint32         // session the helper runs in
	lastStart  time.Time
	failStreak int
}

func newSupervisor(helperArgs []string) (*supervisor, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	// Put helpers in a job that kills them if the service goes away.
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, fmt.Errorf("CreateJobObject: %w", err)
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
		BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{
			LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE,
		},
	}
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		return nil, fmt.Errorf("SetInformationJobObject: %w", err)
	}
	return &supervisor{exe: exe, helperArgs: helperArgs, job: job}, nil
}

func (s *supervisor) close() {
	s.stopHelper()
	windows.CloseHandle(s.job)
}

// reconcile makes sure a helper is running in the current console
// session.
func (s *supervisor) reconcile() {
	console := windows.WTSGetActiveConsoleSessionId()
	if s.proc != 0 {
		exited := false
		if ev, _ := windows.WaitForSingleObject(s.proc, 0); ev == windows.WAIT_OBJECT_0 {
			var code uint32
			windows.GetExitCodeProcess(s.proc, &code)
			log.Printf("helper in session %d exited with code %d", s.session, code)
			windows.CloseHandle(s.proc)
			s.proc = 0
			exited = true
			if time.Since(s.lastStart) < 10*time.Second {
				s.failStreak++
			} else {
				s.failStreak = 0
			}
		}
		if !exited && s.session == console {
			return
		}
		if !exited {
			log.Printf("console session changed from %d to %d; restarting helper", s.session, console)
			s.stopHelper()
		}
	}
	if console == 0xFFFFFFFF {
		return // no console session (transitioning); try again later
	}
	if backoff := time.Duration(min(s.failStreak, 5)) * 2 * time.Second; time.Since(s.lastStart) < backoff {
		return
	}
	if err := s.startHelper(console); err != nil {
		log.Printf("starting helper in session %d: %v", console, err)
		s.lastStart = time.Now()
		s.failStreak++
	}
}

func (s *supervisor) stopHelper() {
	if s.proc == 0 {
		return
	}
	windows.TerminateProcess(s.proc, 1)
	windows.WaitForSingleObject(s.proc, 5000)
	windows.CloseHandle(s.proc)
	s.proc = 0
}

// startHelper starts the helper in session as SYSTEM.
func (s *supervisor) startHelper(session uint32) error {
	var self windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(),
		windows.TOKEN_DUPLICATE|windows.TOKEN_QUERY|windows.TOKEN_ASSIGN_PRIMARY|windows.TOKEN_ADJUST_DEFAULT|windows.TOKEN_ADJUST_SESSIONID,
		&self); err != nil {
		return fmt.Errorf("OpenProcessToken: %w", err)
	}
	defer self.Close()
	var tok windows.Token
	if err := windows.DuplicateTokenEx(self, windows.MAXIMUM_ALLOWED, nil, windows.SecurityImpersonation, windows.TokenPrimary, &tok); err != nil {
		return fmt.Errorf("DuplicateTokenEx: %w", err)
	}
	defer tok.Close()
	if err := windows.SetTokenInformation(tok, windows.TokenSessionId, (*byte)(unsafe.Pointer(&session)), 4); err != nil {
		return fmt.Errorf("SetTokenInformation(TokenSessionId): %w", err)
	}

	args := append([]string{"-logfile", filepath.Join(StateDir(), "helper.log")}, s.helperArgs...)
	cmdline := syscall.EscapeArg(s.exe)
	for _, a := range args {
		cmdline += " " + syscall.EscapeArg(a)
	}
	cmd, err := windows.UTF16PtrFromString(cmdline)
	if err != nil {
		return err
	}
	desk, _ := windows.UTF16PtrFromString(`winsta0\default`)
	si := &windows.StartupInfo{Cb: uint32(unsafe.Sizeof(windows.StartupInfo{})), Desktop: desk}
	var pi windows.ProcessInformation
	const createNoWindow = 0x08000000
	if err := windows.CreateProcessAsUser(tok, nil, cmd, nil, nil, false,
		createNoWindow|windows.CREATE_SUSPENDED, nil, nil, si, &pi); err != nil {
		return fmt.Errorf("CreateProcessAsUser: %w", err)
	}
	if err := windows.AssignProcessToJobObject(s.job, pi.Process); err != nil {
		log.Printf("AssignProcessToJobObject: %v", err)
	}
	windows.ResumeThread(pi.Thread)
	windows.CloseHandle(pi.Thread)
	s.proc, s.session, s.lastStart = pi.Process, session, time.Now()
	log.Printf("started helper pid %d in session %d", pi.ProcessId, session)
	return nil
}

// Install registers and starts the service. helperArgs are the server
// flags for the helper. If controlUser is non-empty, that account is
// also allowed to start and stop the service (useful for development
// without an elevated shell).
func Install(helperArgs []string, controlUser string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	m, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("connecting to the service manager (run as administrator): %w", err)
	}
	defer m.Disconnect()
	if s, err := m.OpenService(Name); err == nil {
		s.Close()
		return fmt.Errorf("service %q already exists; uninstall it first", Name)
	}
	s, err := m.CreateService(Name, exe, mgr.Config{
		DisplayName: "winrdp remote desktop server",
		Description: "Shares the console desktop over RDP.",
		StartType:   mgr.StartAutomatic,
	}, append([]string{"service"}, helperArgs...)...)
	if err != nil {
		return err
	}
	defer s.Close()
	s.SetRecoveryActions([]mgr.RecoveryAction{
		{Type: mgr.ServiceRestart, Delay: 5 * time.Second},
	}, 60)
	if controlUser != "" {
		if err := grantControl(Name, controlUser); err != nil {
			return fmt.Errorf("granting %s control of the service: %w", controlUser, err)
		}
	}
	return s.Start()
}

// grantControl lets user start, stop and query the service by appending
// an ACE to the service's DACL via sc.exe.
func grantControl(name, user string) error {
	sid, _, _, err := windows.LookupSID("", user)
	if err != nil {
		return err
	}
	out, err := runOutput("sc.exe", "sdshow", name)
	if err != nil {
		return err
	}
	sddl := strings.TrimSpace(out)
	ace := fmt.Sprintf("(A;;RPWPLCLORC;;;%s)", sid.String())
	if i := strings.Index(sddl, "S:"); i >= 0 {
		sddl = sddl[:i] + ace + sddl[i:]
	} else {
		sddl += ace
	}
	_, err = runOutput("sc.exe", "sdset", name, sddl)
	return err
}

// Uninstall stops and deletes the service.
func Uninstall() error {
	m, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("connecting to the service manager (run as administrator): %w", err)
	}
	defer m.Disconnect()
	s, err := m.OpenService(Name)
	if err != nil {
		return err
	}
	defer s.Close()
	if st, err := s.Control(svc.Stop); err == nil {
		for i := 0; i < 50 && st.State != svc.Stopped; i++ {
			time.Sleep(100 * time.Millisecond)
			if st, err = s.Query(); err != nil {
				break
			}
		}
	}
	return s.Delete()
}
