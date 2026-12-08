// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

//go:build windows

// Package winsvc runs yardparty as a Windows service.
//
// The service runs as LocalSystem in session 0. It owns the network
// listener and all RDP protocol state, but session 0 has no access to
// the interactive console's display, so it starts a helper process
// ("yardparty helper") in the active console session, still running as
// SYSTEM so that it can capture and control the secure (Winlogon)
// desktop: the lock screen, UAC prompts and the logon screen. The
// service talks to the helper over a pair of inherited anonymous pipes
// using package deskipc. When the console session changes (log on, log
// off, unlock after a logon-screen session, user switch) or the helper
// exits, the service starts a new helper and RDP connections carry on
// with it.
package winsvc

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/bradfitz/yardparty/deskipc"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

// Name is the Windows service name.
const Name = "yardparty"

// StateDir is where the service keeps logs and state.
func StateDir() string {
	return filepath.Join(os.Getenv("ProgramData"), "yardparty")
}

// IsService reports whether the process is running as a Windows service.
func IsService() bool {
	ok, _ := svc.IsWindowsService()
	return ok
}

// Run runs the service. serve runs the RDP server, getting desktops from
// hub; it should return only on a fatal error.
func Run(serve func(hub *deskipc.Hub) error) error {
	if err := os.MkdirAll(StateDir(), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(StateDir(), "service.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err == nil {
		log.SetOutput(f)
		os.Stderr = f
	}
	log.Printf("service starting")
	return svc.Run(Name, &handler{serve: serve})
}

type handler struct {
	serve func(*deskipc.Hub) error
}

func (h *handler) Execute(args []string, reqs <-chan svc.ChangeRequest, status chan<- svc.Status) (bool, uint32) {
	status <- svc.Status{State: svc.StartPending}
	hub := deskipc.NewHub()
	sup, err := NewSupervisor(SupervisorConfig{Hub: hub})
	if err != nil {
		log.Printf("supervisor: %v", err)
		return true, 1
	}
	defer sup.Close()
	serveErr := make(chan error, 1)
	go func() { serveErr <- h.serve(hub) }()
	status <- svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown | svc.AcceptSessionChange}

	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	sup.Reconcile()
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
				sup.Reconcile()
			}
		case <-tick.C:
			sup.Reconcile()
		case err := <-serveErr:
			log.Printf("server failed: %v", err)
			return true, 2
		}
	}
}

// SupervisorConfig configures a [Supervisor].
type SupervisorConfig struct {
	// Hub receives the active helper client. If nil, a new [deskipc.Hub]
	// is created.
	Hub *deskipc.Hub

	// Exe is the path to the helper executable. If empty, os.Executable()
	// is used.
	Exe string

	// HelperArgs returns the command-line arguments passed to Exe to run
	// the desktop helper with the inherited read and write pipe handles.
	// If nil, defaults to yardparty's built-in "helper" subcommand args.
	HelperArgs func(readHandle, writeHandle uintptr) []string

	// Logf, if non-nil, receives log output. Otherwise log.Printf is used.
	Logf func(format string, args ...any)
}

// Supervisor keeps one helper process running as SYSTEM in the active
// Windows console session and connects it to a [deskipc.Hub].
type Supervisor struct {
	exe        string
	hub        *deskipc.Hub
	helperArgs func(readHandle, writeHandle uintptr) []string
	logf       func(format string, args ...any)
	job        windows.Handle

	mu         sync.Mutex
	closed     bool
	stopCh     chan struct{}   // non-nil if Start was called
	doneCh     chan struct{}   // closed when Start's goroutine exits
	proc       windows.Handle  // current helper, or 0
	client     *deskipc.Client // connection to the current helper
	session    uint32          // session the helper runs in
	lastStart  time.Time
	failStreak int
}

// NewSupervisor creates a [Supervisor] that manages a console-session
// desktop helper process. Call [Supervisor.Start] to run its background
// reconciliation loop, or call [Supervisor.Reconcile] periodically.
func NewSupervisor(cfg SupervisorConfig) (*Supervisor, error) {
	exe := cfg.Exe
	if exe == "" {
		var err error
		exe, err = os.Executable()
		if err != nil {
			return nil, err
		}
	}
	hub := cfg.Hub
	if hub == nil {
		hub = deskipc.NewHub()
	}
	logf := cfg.Logf
	if logf == nil {
		logf = log.Printf
	}
	helperArgs := cfg.HelperArgs
	if helperArgs == nil {
		helperArgs = func(readHandle, writeHandle uintptr) []string {
			return []string{"helper",
				"-ipc", fmt.Sprintf("%d,%d", readHandle, writeHandle),
				"-logfile", filepath.Join(StateDir(), "helper.log"),
			}
		}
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
		windows.CloseHandle(job)
		return nil, fmt.Errorf("SetInformationJobObject: %w", err)
	}
	return &Supervisor{
		exe:        exe,
		hub:        hub,
		helperArgs: helperArgs,
		logf:       logf,
		job:        job,
	}, nil
}

// Hub returns the [deskipc.Hub] managed by s.
func (s *Supervisor) Hub() *deskipc.Hub { return s.hub }

// Start starts a background goroutine that reconciles the helper process
// immediately and every two seconds until [Supervisor.Close] is called.
func (s *Supervisor) Start() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.stopCh != nil {
		return
	}
	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	s.stopCh = stopCh
	s.doneCh = doneCh
	go func() {
		defer close(doneCh)
		s.Reconcile()
		tick := time.NewTicker(2 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-stopCh:
				return
			case <-tick.C:
				s.Reconcile()
			}
		}
	}()
}

// Close stops the background reconciliation loop (if started), terminates
// any running helper process, and releases the Windows job handle.
func (s *Supervisor) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	stopCh := s.stopCh
	doneCh := s.doneCh
	s.mu.Unlock()

	if stopCh != nil {
		close(stopCh)
		<-doneCh
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopHelperLocked()
	if s.job != 0 {
		windows.CloseHandle(s.job)
		s.job = 0
	}
}

// Reconcile makes sure a helper is running in the current console
// session.
func (s *Supervisor) Reconcile() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	console := windows.WTSGetActiveConsoleSessionId()
	if s.proc != 0 {
		exited := false
		if ev, _ := windows.WaitForSingleObject(s.proc, 0); ev == windows.WAIT_OBJECT_0 || s.client.Broken() {
			var code uint32
			windows.GetExitCodeProcess(s.proc, &code)
			s.logf("helper in session %d exited (code %d) or its pipe broke", s.session, code)
			s.stopHelperLocked()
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
			s.logf("console session changed from %d to %d; restarting helper", s.session, console)
			s.stopHelperLocked()
		}
	}
	if console == 0xFFFFFFFF {
		return // no console session (transitioning); try again later
	}
	if backoff := time.Duration(min(s.failStreak, 5)) * 2 * time.Second; time.Since(s.lastStart) < backoff {
		return
	}
	if err := s.startHelperLocked(console); err != nil {
		s.logf("starting helper in session %d: %v", console, err)
		s.lastStart = time.Now()
		s.failStreak++
	}
}

func (s *Supervisor) stopHelperLocked() {
	if s.client != nil {
		s.hub.Set(nil)
		s.client.Close()
		s.client = nil
	}
	if s.proc == 0 {
		return
	}
	windows.TerminateProcess(s.proc, 1)
	windows.WaitForSingleObject(s.proc, 5000)
	windows.CloseHandle(s.proc)
	s.proc = 0
}

// pipePair is the service's ends of the two pipes to a helper.
type pipePair struct {
	r, w *os.File
}

func (p pipePair) Read(b []byte) (int, error)  { return p.r.Read(b) }
func (p pipePair) Write(b []byte) (int, error) { return p.w.Write(b) }
func (p pipePair) Close() error {
	p.r.Close()
	return p.w.Close()
}

// makePipe creates an anonymous pipe in which only the end the helper
// uses (the read end if childReads) is inheritable.
func makePipe(childReads bool) (parent, child windows.Handle, err error) {
	var r, w windows.Handle
	sa := &windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), InheritHandle: 1}
	if err := windows.CreatePipe(&r, &w, sa, 1<<20); err != nil {
		return 0, 0, err
	}
	parent, child = w, r
	if !childReads {
		parent, child = r, w
	}
	windows.SetHandleInformation(parent, windows.HANDLE_FLAG_INHERIT, 0)
	return parent, child, nil
}

// startHelperLocked starts the helper in session as SYSTEM.
func (s *Supervisor) startHelperLocked(session uint32) error {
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

	toChildParent, toChildChild, err := makePipe(true)
	if err != nil {
		return fmt.Errorf("CreatePipe: %w", err)
	}
	fromChildParent, fromChildChild, err := makePipe(false)
	if err != nil {
		windows.CloseHandle(toChildParent)
		windows.CloseHandle(toChildChild)
		return fmt.Errorf("CreatePipe: %w", err)
	}
	// The child's ends are needed only until it has inherited them.
	defer windows.CloseHandle(toChildChild)
	defer windows.CloseHandle(fromChildChild)
	pipes := pipePair{
		r: os.NewFile(uintptr(fromChildParent), "helper-out"),
		w: os.NewFile(uintptr(toChildParent), "helper-in"),
	}

	args := s.helperArgs(uintptr(toChildChild), uintptr(fromChildChild))
	cmdline := syscall.EscapeArg(s.exe)
	for _, a := range args {
		cmdline += " " + syscall.EscapeArg(a)
	}
	cmd, err := windows.UTF16PtrFromString(cmdline)
	if err != nil {
		pipes.Close()
		return err
	}
	desk, _ := windows.UTF16PtrFromString(`winsta0\default`)
	si := &windows.StartupInfo{Cb: uint32(unsafe.Sizeof(windows.StartupInfo{})), Desktop: desk}
	var pi windows.ProcessInformation
	const createNoWindow = 0x08000000
	if err := windows.CreateProcessAsUser(tok, nil, cmd, nil, nil, true,
		createNoWindow|windows.CREATE_SUSPENDED, nil, nil, si, &pi); err != nil {
		pipes.Close()
		return fmt.Errorf("CreateProcessAsUser: %w", err)
	}
	if err := windows.AssignProcessToJobObject(s.job, pi.Process); err != nil {
		s.logf("AssignProcessToJobObject: %v", err)
	}
	windows.ResumeThread(pi.Thread)
	windows.CloseHandle(pi.Thread)
	s.proc, s.session, s.lastStart = pi.Process, session, time.Now()
	s.client = deskipc.NewClient(pipes)
	s.hub.Set(s.client)
	s.logf("started helper pid %d in session %d", pi.ProcessId, session)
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
		DisplayName: "yardparty remote desktop server",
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
