//go:build windows

package platform

import (
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
)

// WindowsPlatform implements Platform for Claude Desktop on Windows.
//
// Primary target: the STANDALONE (non-Store) Claude Desktop build from
// claude.com/download, which installs a directly-invocable claude.exe and
// respects --user-data-dir, mirroring the macOS model. This is "Option B" in
// docs/superpowers/specs/2026-07-23-windows-port-foundation-design-draft.md.
//
// The Microsoft Store build installed today (package AnthropicPBC.Claude) takes
// that path too: its executable under Program Files\WindowsApps cannot be
// started directly, but the claude-desktop-msstore.exe alias it installs
// forwards --user-data-dir, so findClaudeExecutable returns the alias when there
// is no standalone build. The older Store package (Claude_<hash>) is the one the
// slot swap in windows_msix.go is for.
type WindowsPlatform struct{}

func New() Platform {
	return &WindowsPlatform{}
}

// AppSupportDir returns the roaming app-data root (%APPDATA%), the Windows
// analog of macOS ~/Library/Application Support. For the standalone build the
// default profile is %APPDATA%\Claude and MCS-managed profiles are sibling
// %APPDATA%\Claude<Name> dirs, mirroring darwin's Claude<Name> layout.
//
// NOTE (MSIX, deferred): the Store build's real data root is
// %LOCALAPPDATA%\Packages\Claude_<hash>\LocalCache\Roaming\Claude, discovered by
// globbing Packages\Claude_*. Add an MSIX branch here once Option A is decided.
func (w *WindowsPlatform) AppSupportDir() string {
	if appData := os.Getenv("APPDATA"); appData != "" {
		return appData
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, "AppData", "Roaming")
}

// isMSIX reports whether the Store/MSIX build is the active target. The
// standalone build is preferred when both are installed.
func (w *WindowsPlatform) isMSIX() bool {
	if _, err := findClaudeExecutable(); err == nil {
		return false
	}
	return msixRoamingDir() != ""
}

func (w *WindowsPlatform) FindProfiles() ([]*ProfileInfo, error) {
	if w.isMSIX() {
		return w.msixFindProfiles()
	}

	root := w.AppSupportDir()
	if root == "" {
		return nil, fmt.Errorf("could not determine %%APPDATA%% directory")
	}

	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}

	var profiles []*ProfileInfo
	for _, entry := range entries {
		if entry.IsDir() && strings.HasPrefix(entry.Name(), "Claude") {
			fullPath := filepath.Join(root, entry.Name())
			profiles = append(profiles, w.inspectProfile(entry.Name(), fullPath))
		}
	}
	return profiles, nil
}

// msixFindProfiles lists the MCS-managed Store profiles: the active one (the
// slot) named per state, plus every parked profile under the container. All are
// marked Managed so the tray shows them even before they have session data.
func (w *WindowsPlatform) msixFindProfiles() ([]*ProfileInfo, error) {
	roaming := msixRoamingDir()
	if roaming == "" {
		return nil, fmt.Errorf("Store Claude Desktop data directory not found")
	}
	return w.msixFindProfilesIn(roaming)
}

// msixFindProfilesIn takes the roaming dir explicitly so it can be tested without
// a real Store install, the same way msixParkForNewIn and msixSwapToIn are.
func (w *WindowsPlatform) msixFindProfilesIn(roaming string) ([]*ProfileInfo, error) {
	st := readMSIXStateIn(roaming)

	var profiles []*ProfileInfo
	slot := msixSlotDir(roaming)
	if fi, err := os.Stat(slot); err == nil && fi.IsDir() {
		p := w.inspectProfile(st.Current, slot)
		p.Managed = true
		profiles = append(profiles, p)
	} else if msixStateRecorded(roaming) {
		// No slot directory, but MCS has recorded which profile belongs in it. That
		// is a real, expected state: creating a profile parks the live slot and
		// leaves the slot absent on purpose so the packaged app makes a clean one.
		// state.json still names the current profile and the user has just been told
		// to sign in to it, so it has to be listed. Before this, the account list
		// silently dropped the current profile for that whole window.
		//
		// The state.json check is what keeps this honest. readMSIXStateIn falls back
		// to "Claude" when it finds no file, so without it a machine where MCS has
		// never run — no state, no slot — would be shown a profile called "Claude"
		// that does not exist and never did, with a prompt to go and sign in to it.
		profiles = append(profiles, &ProfileInfo{
			Name: st.Current, Path: slot, Exists: false,
			UUIDBuckets: map[string]int{}, Managed: true,
		})
	}
	if entries, err := os.ReadDir(msixContainerDir(roaming)); err == nil {
		for _, e := range entries {
			if e.IsDir() {
				p := w.inspectProfile(e.Name(), filepath.Join(msixContainerDir(roaming), e.Name()))
				p.Managed = true
				profiles = append(profiles, p)
			}
		}
	}
	return profiles, nil
}

// inspectProfile mirrors the darwin implementation. It is duplicated here rather
// than shared because darwin.go carries a //go:build darwin tag; a later cleanup
// could hoist inspectProfile/countJSONFiles into platform.go (no build tag).
func (w *WindowsPlatform) inspectProfile(name, path string) *ProfileInfo {
	info := &ProfileInfo{
		Name:        name,
		Path:        path,
		Exists:      true,
		UUIDBuckets: make(map[string]int),
	}

	sessionsDir := GetProfileSessionsDir(path)
	if fi, err := os.Stat(sessionsDir); err == nil && fi.IsDir() {
		info.HasSessionsDir = true
		if uuidEntries, err := os.ReadDir(sessionsDir); err == nil {
			for _, uuidEntry := range uuidEntries {
				if uuidEntry.IsDir() {
					uuidPath := filepath.Join(sessionsDir, uuidEntry.Name())
					info.UUIDBuckets[uuidEntry.Name()] = countJSONFiles(uuidPath)
				}
			}
		}
	}
	return info
}

func countJSONFiles(dirPath string) int {
	count := 0
	_ = filepath.Walk(dirPath, func(path string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() && strings.HasSuffix(info.Name(), ".json") {
			count++
		}
		return nil
	})
	return count
}

// procInfo is one Claude.exe process as reported by Win32_Process.
type procInfo struct {
	pid     int
	exePath string
	cmdLine string
}

// IsAppRunning reports whether any Claude Desktop process is active, returning
// the command line of each so DetectRunningProfile can parse --user-data-dir.
// It counts only Desktop processes, deliberately excluding the Claude Code CLI
// (also named claude.exe, but living under \claude-code\).
func (w *WindowsPlatform) IsAppRunning() (bool, []string, error) {
	procs, err := queryClaudeProcesses()
	if err != nil {
		return false, nil, err
	}
	var lines []string
	for _, p := range procs {
		if isDesktopProcess(p) {
			lines = append(lines, p.cmdLine)
		}
	}
	return len(lines) > 0, lines, nil
}

// isDesktopProcess decides whether a claude.exe process is the Desktop app
// rather than the bundled Claude Code CLI. The CLI is named claude.exe too but
// lives under ...\claude-code\<ver>\claude.exe; killing or counting it would be
// wrong (and, when MCS runs inside a Desktop Code tab, self-destructive).
func isDesktopProcess(p procInfo) bool {
	hay := strings.ToLower(p.exePath + " " + p.cmdLine)
	if strings.Contains(hay, `\claude-code\`) {
		return false // the Claude Code CLI, not the Desktop app
	}
	if strings.Contains(hay, `\anthropicclaude\`) {
		return true // standalone build
	}
	if strings.Contains(hay, `\windowsapps\claude_`) {
		return true // MSIX / Store build, old package
	}
	if strings.Contains(hay, `\windowsapps\anthropicpbc.claude_`) {
		return true // Store build, package AnthropicPBC.Claude
	}
	if strings.Contains(hay, `\microsoft\windowsapps\`+storeAliasName) {
		// The same build started through its alias: the command line names the
		// alias, so this still holds when no executable path is reported.
		return true
	}
	return false
}

// DetectRunningProfile returns the profile path of the running Desktop process,
// matched against known profiles, or "" if none / not detectable.
//
// NOTE (MSIX, deferred): the Store build reports its virtualized default path
// (%APPDATA%\Claude) in the command line, which is NOT where its files actually
// live (LocalCache). For the standalone target the reported path IS the real
// path, so a direct match works.
//
// It reports the first profile found when several are running, so callers that
// need all of them must use DetectRunningProfiles instead.
func (w *WindowsPlatform) DetectRunningProfile() (string, error) {
	running, err := w.DetectRunningProfiles()
	if err != nil || len(running) == 0 {
		return "", err
	}
	return running[0], nil
}

// DetectRunningProfiles returns every profile Claude Desktop is running on.
//
// On the Store build that is at most one: every profile shares a single slot
// directory, so two of them cannot be live at the same time.
//
// The standalone build lists what carries a --user-data-dir it recognises, plus
// the default profile when its main process carries no flag at all. See
// runningProfilesInProcsWindows for why that fallback has to be here.
func (w *WindowsPlatform) DetectRunningProfiles() ([]string, error) {
	if w.isMSIX() {
		// The Store build always runs out of the single slot dir; its identity is
		// whichever profile MCS last swapped in (tracked in state). Return the slot
		// path so it matches the current profile's ProfileInfo.Path.
		//
		// Two measured facts (Windows 11, Claude Desktop 1.24012.9.0) are why this
		// shortcut has to exist rather than being an optimisation:
		//
		//  1. The Store build's MAIN process carries no --user-data-dir at all.
		//     Only its helpers (crashpad, gpu, renderer, network) do. Enumerating
		//     by that flag would find the profile through child processes or miss
		//     it entirely, depending on what happened to be alive.
		//  2. The path those helpers report is the virtualized spelling,
		//     C:\Users\<u>\AppData\Roaming\Claude, while the profile really lives
		//     under ...\AppData\Local\Packages\Claude_<pub>\LocalCache\Roaming\Claude.
		//     SamePath compares text, so matching Store command lines against
		//     ProfileInfo.Path would never hit. Anything that needs to do that has
		//     to check both spellings and confirm the redirect with os.SameFile,
		//     the way the slot-blocker detection does.
		running, _, err := w.IsAppRunning()
		if err != nil {
			return nil, err
		}
		if !running {
			return nil, nil
		}
		return []string{msixSlotDir(msixRoamingDir())}, nil
	}

	running, procs, err := w.IsAppRunning()
	if err != nil {
		return nil, err
	}
	if !running {
		return nil, nil
	}
	profiles, err := w.FindProfiles()
	if err != nil {
		return nil, err
	}
	return runningProfilesInProcsWindows(procs, profiles, w.defaultProfilePath()), nil
}

// defaultProfilePath is where the standalone build keeps its data when nothing
// tells it otherwise: %APPDATA%\Claude, the sibling of the Claude<Name> dirs MCS
// creates. Empty when %APPDATA% cannot be resolved, which
// runningProfilesInProcsWindows treats as "no default to attribute anything to".
func (w *WindowsPlatform) defaultProfilePath() string {
	root := w.AppSupportDir()
	if root == "" {
		return ""
	}
	return filepath.Join(root, msixSlotName)
}

// runningProfilesInProcsWindows returns every known profile named by a
// --user-data-dir in the given command lines, in the order the processes appear
// and without repeats. Pure so the matching is tested rather than assumed.
//
// A main process carrying no --user-data-dir is the DEFAULT profile,
// %APPDATA%\Claude, for the same reason it is on macOS: Claude Desktop started
// from the Start menu, a shortcut, a login item or its own updater passes no
// flag, and falls back there. Matching on the flag alone made that process
// invisible, which is worse here than a wrong "what to reopen" answer: it is the
// input to the guard that stops a removal renaming a directory Claude has open,
// so on a standalone install the whole guard was absent for exactly the users who
// never launch Claude through MCS.
//
// Unlike macOS the two kinds of process share one executable path, so the marker
// has to be the command line instead: Chromium gives every child process a
// --type=, and only the app's own process runs without one. Counting the children
// would report the default profile as running whenever any profile was, since the
// helpers of a flagged parent are not themselves flagged in every build.
//
// The MSIX build never reaches this function; DetectRunningProfiles answers it
// from the slot directory above, because there the main process carries no flag
// even when MCS put the profile there itself.
func runningProfilesInProcsWindows(procs []string, profiles []*ProfileInfo, defaultPath string) []string {
	var out []string
	add := func(path string) {
		for _, seen := range out {
			if sameWindowsPath(seen, path) {
				return
			}
		}
		out = append(out, path)
	}
	for _, line := range procs {
		udd := extractUserDataDir(line)
		if udd == "" {
			if defaultPath != "" && !strings.Contains(line, electronChildFlag) {
				add(defaultPath)
			}
			continue
		}
		for _, p := range profiles {
			if sameWindowsPath(udd, p.Path) {
				add(p.Path)
			}
		}
	}
	return out
}

// extractUserDataDir pulls the value of --user-data-dir= out of a command line.
// On Windows the path may be quoted ("--user-data-dir=\"C:\\...\\Claude\"") or
// bare (--user-data-dir=C:\...\Claude), so both forms are handled. Both were
// observed on one machine in one app: every helper quotes the value, the
// crashpad handler does not.
//
// Known gap, unverified: the bare form ends at the first space, so a profile
// path containing one (C:\Users\Sample Smith\...) would be truncated if Chromium
// also passes it bare there. It may not — quoting the whole switch is the usual
// behaviour when a value contains spaces, and the quoted form is what the
// helpers already emit. Settling it needs a Windows account whose name has a
// space in it.
func extractUserDataDir(cmdLine string) string {
	const flag = "--user-data-dir="
	idx := strings.Index(cmdLine, flag)
	if idx < 0 {
		return ""
	}
	rest := cmdLine[idx+len(flag):]
	if rest == "" {
		return ""
	}
	if rest[0] == '"' {
		rest = rest[1:]
		if end := strings.IndexByte(rest, '"'); end >= 0 {
			return rest[:end]
		}
		return rest
	}
	if end := strings.IndexByte(rest, ' '); end >= 0 {
		return rest[:end]
	}
	return rest
}

// sameWindowsPath compares two Windows paths case-insensitively after cleaning,
// since NTFS is case-insensitive and separators/./ segments may differ.
func sameWindowsPath(a, b string) bool {
	return SamePath(a, b)
}

// TerminateApp closes all Claude Desktop processes and confirms they are gone.
// It kills by PID (only Desktop PIDs), never by image name, so the identically
// named Claude Code CLI is never affected. Returning success while a process
// still holds the profile would let the caller sync into a live-writing profile
// and corrupt the shared session index, so the final state is verified.
//
// On the Store build it then closes whatever else is running out of the live
// slot. Every caller of this method goes on to rename, copy or archive that one
// directory, and Windows will not let it while a program is loaded from inside —
// see the commentary in windows_msix_blockers.go. The CLI exemption above still
// holds for the image-name pass; the slot pass excludes MCS's own parent chain
// instead, which is the case that exemption was really protecting.
//
// That slot pass is best-effort and cannot fail this method. The error here means
// one specific thing to callers — "Desktop is still up, nothing was closed, so no
// relaunch is owed" — and it has to keep meaning it, because by the time the slot
// pass runs Desktop IS closed. A blocker it cannot clear surfaces from the rename
// instead, which names the holder and rolls back.
func (w *WindowsPlatform) TerminateApp() error {
	desktopPIDs := func() []int {
		procs, err := queryClaudeProcesses()
		if err != nil {
			return nil
		}
		var pids []int
		for _, p := range procs {
			if isDesktopProcess(p) && p.pid > 0 {
				pids = append(pids, p.pid)
			}
		}
		return pids
	}

	// Desktop may already be closed — the user can have quit it themselves. That
	// is not a reason to return early: the slot pass below still has to run, and
	// the helpers it looks for outlive Desktop by design.
	if pids := desktopPIDs(); len(pids) > 0 {
		// Graceful close first: taskkill without /F posts WM_CLOSE to the tree.
		for _, pid := range pids {
			c := exec.Command("taskkill", "/PID", strconv.Itoa(pid), "/T")
			hideConsole(c)
			_ = c.Run()
		}
		time.Sleep(1 * time.Second)

		if still, _, _ := w.IsAppRunning(); still {
			// Force kill the tree.
			for _, pid := range desktopPIDs() {
				c := exec.Command("taskkill", "/F", "/PID", strconv.Itoa(pid), "/T")
				hideConsole(c)
				_ = c.Run()
			}
			time.Sleep(500 * time.Millisecond)
		}

		still, _, err := w.IsAppRunning()
		if err != nil {
			return err
		}
		if still {
			return fmt.Errorf("failed to terminate Claude Desktop: process still running after force kill")
		}
	}
	if w.isMSIX() {
		if roaming := msixRoamingDir(); roaming != "" {
			msixClearSlotBlockers(roaming)
		}
	}
	return nil
}

// LaunchProfile launches the standalone Claude Desktop with the given profile
// as its --user-data-dir. If only the MSIX/Store build is installed, the
// standalone executable will not be found and a descriptive error is returned.
func (w *WindowsPlatform) LaunchProfile(profilePath string) error {
	if w.isMSIX() {
		return w.msixLaunchProfile(profilePath)
	}
	exe, err := findClaudeExecutable()
	if err != nil {
		return err
	}
	// Any sign-in on this profile comes back through claude://, which the shell
	// resolves without our --user-data-dir, so it would land in the default
	// profile. Hold the handler on this profile while Claude runs on it. Whether
	// a sign-in is coming cannot be told in advance: see protocolhandler_windows.go.
	if holdsProtocolHandler(profilePath, w.defaultProfilePath()) {
		HoldProtocolHandler(profilePath, func() (bool, error) {
			return w.isRunningOn(profilePath)
		})
	} else if err := ReleaseProtocolHandlerHold(); err != nil {
		log.Printf("could not restore the claude:// handler: %v", err)
	}
	// Start (not Run) so we return immediately, like macOS `open -n`.
	return exec.Command(exe, "--user-data-dir="+profilePath).Start()
}

// holdsProtocolHandler reports whether launching profilePath needs the
// claude:// handler held on it: every profile except the default one, which the
// handler Claude registers already opens. Deliberately not a question about the
// profile's account; a signed-in profile can still be asked to sign in again.
func holdsProtocolHandler(profilePath, defaultPath string) bool {
	return defaultPath == "" || !sameWindowsPath(profilePath, defaultPath)
}

// isRunningOn reports whether a Claude Desktop process carries profilePath as
// its --user-data-dir. It reads the processes directly rather than going
// through DetectRunningProfiles, which also scans every profile's sessions.
func (w *WindowsPlatform) isRunningOn(profilePath string) (bool, error) {
	_, cmdLines, err := w.IsAppRunning()
	if err != nil {
		return false, err
	}
	for _, line := range cmdLines {
		if sameWindowsPath(extractUserDataDir(line), profilePath) {
			return true, nil
		}
	}
	return false, nil
}

// ResumeProtocolHandlerHold re-establishes the claude:// hold when the process
// that owned it has gone: the hold lives in the panel process, and the tray
// restarts a panel that crashed without letting it restore anything. If Claude
// is running on a non-default profile the hold is taken up again for it;
// otherwise a handler left pointed by the dead process is put back.
func (w *WindowsPlatform) ResumeProtocolHandlerHold() {
	if w.isMSIX() {
		return // the Store build swaps folders and never rewrites the handler
	}
	_, cmdLines, err := w.IsAppRunning()
	if err != nil {
		log.Printf("could not check which profile Claude is on: %v", err)
		return
	}
	if p := heldProfileInCmdLines(cmdLines, w.defaultProfilePath()); p != "" {
		log.Printf("Claude is already running on %s; holding the claude:// handler for it", p)
		HoldProtocolHandler(p, func() (bool, error) { return w.isRunningOn(p) })
		return
	}
	if err := restoreProtocolHandlerUnlessHeld(); err != nil {
		log.Printf("could not restore the claude:// handler: %v", err)
	}
}

// heldProfileInCmdLines returns the first profile in Claude's command lines
// that needs the handler held, or "" when Claude runs on none of them.
func heldProfileInCmdLines(cmdLines []string, defaultPath string) string {
	for _, line := range cmdLines {
		if p := extractUserDataDir(line); p != "" && holdsProtocolHandler(p, defaultPath) {
			return p
		}
	}
	return ""
}

// msixLaunchProfile switches the Store build to the profile at profilePath by
// swapping it into the live slot, then relaunching the packaged app. If the path
// already is the slot (the current profile), it just reopens the app. Caller
// (SafeSwitch) has already terminated Claude.
func (w *WindowsPlatform) msixLaunchProfile(profilePath string) error {
	roaming := msixRoamingDir()
	if roaming == "" {
		return fmt.Errorf("Store Claude Desktop data directory not found")
	}
	if sameWindowsPath(profilePath, msixSlotDir(roaming)) {
		return msixLaunch()
	}
	if err := msixSwapToIn(roaming, filepath.Base(profilePath)); err != nil {
		if errors.Is(err, ErrClaudeMovedData) {
			// SwitchBlocked normally stops this before Claude is closed. Reaching
			// here means Claude moved its data in between, and Claude is closed
			// now: nothing was swapped, so reopen it as it was.
			if lerr := msixLaunch(); lerr != nil {
				log.Printf("[msix] could not reopen Claude after refusing the switch: %v", lerr)
			}
		}
		return err
	}
	return msixLaunch()
}

// SwitchBlocked refuses a switch or a new profile on a Store install whose data
// Claude has moved out of the package (issue #53), before Claude is closed. See
// msixMovedDataDir.
func (w *WindowsPlatform) SwitchBlocked() error {
	if !w.isMSIX() {
		return nil
	}
	return msixRefuseMovedData(msixRoamingDir())
}

// findClaudeExecutable locates the standalone Claude Desktop executable. Squirrel
// installs a version-independent stub at %LOCALAPPDATA%\AnthropicClaude\claude.exe;
// the versioned binary lives under app-<ver>\claude.exe as a fallback.
//
// NOTE: these paths are the expected standalone layout and are UNVERIFIED
// (design draft probe 4). Confirm on a real standalone install before shipping.
//
// When there is no standalone build it falls back to the Microsoft Store build
// that Store installs are now (package AnthropicPBC.Claude), through its app
// execution alias. That build takes --user-data-dir the same way, so finding it
// here is what puts it on the standalone path rather than the old Store build's
// slot swap (issue #53). Measured on Claude 3.6556.2 from the Store: started
// through the alias with --user-data-dir it logs "[user-data-move]
// stay_chosen_folder" and writes to that folder under %APPDATA%, while its
// own Claude.exe under Program Files\WindowsApps refuses a direct start.
func findClaudeExecutable() (string, error) {
	local := os.Getenv("LOCALAPPDATA")
	var candidates []string
	if local != "" {
		candidates = append(candidates, filepath.Join(local, "AnthropicClaude", "claude.exe"))
		if matches, _ := filepath.Glob(filepath.Join(local, "AnthropicClaude", "app-*", "claude.exe")); len(matches) > 0 {
			candidates = append(candidates, matches...)
		}
	}
	if alias := storeAliasPath(); alias != "" {
		candidates = append(candidates, alias)
	}
	for _, c := range candidates {
		if isLaunchableFile(c) {
			return c, nil
		}
	}
	return "", fmt.Errorf("Claude Desktop executable not found under %%LOCALAPPDATA%%\\AnthropicClaude, and the Microsoft Store build's %s is not installed; "+
		"install Claude Desktop from claude.com/download or the Microsoft Store", storeAliasName)
}

// storeAliasName is the command the Microsoft Store build of Claude Desktop
// (package AnthropicPBC.Claude) installs under %LOCALAPPDATA%\Microsoft\WindowsApps.
// It starts the packaged app with whatever arguments it is given.
const storeAliasName = "claude-desktop-msstore.exe"

// storeAliasPath returns where the Store build's alias lives, or "" when
// %LOCALAPPDATA% is not set.
func storeAliasPath() string {
	local := os.Getenv("LOCALAPPDATA")
	if local == "" {
		return ""
	}
	return filepath.Join(local, "Microsoft", "WindowsApps", storeAliasName)
}

// isLaunchableFile reports whether path names a file rather than a directory.
// An app execution alias is a reparse point, not a regular file, so Lstat is
// asked when Stat cannot follow it.
func isLaunchableFile(path string) bool {
	if fi, err := os.Stat(path); err == nil {
		return !fi.IsDir()
	}
	fi, err := os.Lstat(path)
	return err == nil && !fi.IsDir()
}

// queryClaudeProcesses returns every claude.exe process (Desktop and CLI alike)
// with its PID, executable path and command line, via Win32_Process. Callers
// filter with isDesktopProcess. Fields are separated by an ASCII Unit Separator
// (0x1F) which cannot appear in a Windows command line, avoiding delimiter
// collisions with paths or JSON-bearing arguments.
func queryClaudeProcesses() ([]procInfo, error) {
	const us = "\x1f"
	script := `$us=[char]31
Get-CimInstance Win32_Process -Filter "Name='Claude.exe'" -ErrorAction SilentlyContinue | ForEach-Object { "$($_.ProcessId)$us$($_.ExecutablePath)$us$($_.CommandLine)" }`

	out, err := runPowerShell(script)
	if err != nil {
		return nil, fmt.Errorf("query Claude processes: %w", err)
	}

	var procs []procInfo
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		parts := strings.SplitN(line, us, 3)
		pid, _ := strconv.Atoi(strings.TrimSpace(parts[0]))
		p := procInfo{pid: pid}
		if len(parts) >= 2 {
			p.exePath = parts[1]
		}
		if len(parts) >= 3 {
			p.cmdLine = parts[2]
		}
		procs = append(procs, p)
	}
	return procs, nil
}

// runPowerShell runs a script via powershell.exe -EncodedCommand. Base64/UTF-16LE
// encoding sidesteps all Windows command-line quoting pitfalls (the script may
// contain quotes, spaces and special characters) and needs no shell.
func runPowerShell(script string) (string, error) {
	cmd := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-EncodedCommand", psEncodedCommand(script))
	hideConsole(cmd)
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return string(out), nil
}

func psEncodedCommand(script string) string {
	u16 := utf16.Encode([]rune(script))
	buf := make([]byte, 0, len(u16)*2)
	for _, c := range u16 {
		buf = append(buf, byte(c), byte(c>>8)) // little-endian
	}
	return base64.StdEncoding.EncodeToString(buf)
}

// CreateProfile makes a new profile and returns its identity and data directory.
//
// The two differ on the Store build and that difference is the whole reason this
// returns both: there, the identity is the name written to state.json while the
// directory is the shared slot, always called "Claude". Deriving the identity from
// the directory yields "Claude" for every profile, which names a profile
// FindProfiles never reports.
func (w *WindowsPlatform) CreateProfile(clean string) (string, string, error) {
	if w.isMSIX() {
		roaming := msixRoamingDir()
		if roaming == "" {
			return "", "", fmt.Errorf("Store Claude Desktop data directory not found")
		}
		if err := msixParkForNewIn(roaming, clean); err != nil {
			return "", "", err
		}
		// The slot is deliberately absent now: the packaged app creates a clean one
		// on next launch, which is what makes this a signed-out profile.
		return clean, msixSlotDir(roaming), nil
	}
	root := w.AppSupportDir()
	if root == "" {
		return "", "", fmt.Errorf("could not determine %%APPDATA%% directory")
	}
	identity := profileFolderPrefix + clean
	path := filepath.Join(root, identity)
	if _, err := os.Stat(path); err == nil {
		return "", "", fmt.Errorf("a profile folder named %q already exists", identity)
	}
	if err := os.MkdirAll(path, 0o755); err != nil {
		return "", "", fmt.Errorf("create profile folder: %w", err)
	}
	return identity, path, nil
}

func (w *WindowsPlatform) PrepareRecovery(newProfilePath string, sources []RecoverySource) error {
	if w.isMSIX() {
		// msixParkForNewIn already set PendingMigrateFrom on the parked profile, and
		// msixAttemptMigrationIn copies the bucket matching whatever account the user
		// signs in as — which is exactly this recovery. Nothing to do, and nothing
		// may be written into a slot the app has not created yet.
		//
		// It copies from the one profile it parked, so a ghost split across several
		// profiles recovers only that profile's share here. The rest stays visible as
		// a ghost and can be recovered on a second pass.
		return nil
	}
	return prepareRecoveryByCopy(newProfilePath, sources)
}

func (w *WindowsPlatform) PrepareArchive(keepIdentity, archiveIdentity string) (string, string, error) {
	if !w.isMSIX() {
		root := w.AppSupportDir()
		if root == "" {
			return "", "", fmt.Errorf("could not determine %%APPDATA%% directory")
		}
		return filepath.Join(root, keepIdentity), filepath.Join(root, archiveIdentity), nil
	}
	roaming := msixRoamingDir()
	if roaming == "" {
		return "", "", fmt.Errorf("Store Claude Desktop data directory not found")
	}
	if msixIsSlotOccupant(roaming, archiveIdentity) {
		// The profile to archive is the slot occupant. Renaming the slot away would
		// leave state.json naming a directory that does not exist, so swap the keeper
		// in first: the keeper becomes the active profile — where the user wants to
		// end up anyway — and the other lands in .mcs-profiles, ready to be renamed
		// out. msixSwapToIn rolls its own parking back on failure.
		if err := msixSwapToIn(roaming, keepIdentity); err != nil {
			return "", "", err
		}
	}
	// Resolve after any swap: state.json has moved, and so have both directories.
	return msixProfilePath(roaming, keepIdentity), msixProfilePath(roaming, archiveIdentity), nil
}

// PrepareRemove refuses three things on the Store build, and nothing on the
// standalone one, which has no shared slot.
//
// The slot occupant, because the active profile is addressed through one shared
// directory that state.json names; renaming it away would leave state.json
// pointing at nothing, and unlike a merge there is no keeper to swap in first.
//
// An install with no recorded state, because readMSIXStateIn substitutes the
// default name when there is no file: "the occupant is Claude" and "MCS has never
// run here" come back identical, so the occupant is not knowable and a guess here
// archives the wrong directory.
//
// The pending-migration source, because msixAttemptMigrationIn stats that folder
// and, finding it gone, copies nothing and clears the flag without a word. The
// conversations would survive in the archive and simply never arrive.
func (w *WindowsPlatform) PrepareRemove(identity string) (string, error) {
	if !w.isMSIX() {
		root := w.AppSupportDir()
		if root == "" {
			return "", fmt.Errorf("could not determine %%APPDATA%% directory")
		}
		return filepath.Join(root, identity), nil
	}
	roaming := msixRoamingDir()
	if roaming == "" {
		return "", fmt.Errorf("Store Claude Desktop data directory not found")
	}
	if !msixStateRecorded(roaming) {
		return "", fmt.Errorf("MCS has not set up switching on this install yet, so it cannot tell which account is in use. Run Rescan first")
	}
	if msixIsSlotOccupant(roaming, identity) {
		return "", fmt.Errorf("%q is the account in use. Switch to another account first, then remove it", identity)
	}
	if strings.EqualFold(readMSIXStateIn(roaming).PendingMigrateFrom, identity) {
		return "", fmt.Errorf("%q still has conversations waiting to move into the account you just added. Sign in to that account first, then remove this one", identity)
	}
	return msixProfilePath(roaming, identity), nil
}

// ArchiveDir keeps Store archives inside the package container, beside
// .mcs-profiles, because renames within the container are what the shipped code
// already does successfully and moving out of an MSIX virtualized container is
// unverified. msixFindProfiles enumerates only the slot and .mcs-profiles, so the
// archive stays invisible to scanning either way.
func (w *WindowsPlatform) ArchiveDir() string {
	if w.isMSIX() {
		if roaming := msixRoamingDir(); roaming != "" {
			return filepath.Join(roaming, ".mcs-archive")
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(os.TempDir(), "multi-claude-switcher-archive")
	}
	return filepath.Join(home, ".multi-claude-switcher", "archive")
}

// InstallKind distinguishes the two Windows builds because they behave
// differently enough (shared slot vs. per-profile directory) that a bug report
// naming just "windows" cannot be acted on.
//
// A Store install whose data Claude has moved out of the package says so here,
// since that is the one fact a report about switching doing nothing turns on
// (issue #53). Only the folder name is given: the full path holds the user name.
func (w *WindowsPlatform) InstallKind() string {
	if w.isMSIX() {
		if msixMovedDataDir(msixRoamingDir()) != "" {
			return "store, data moved by Claude to " + claudeMovedDataParent
		}
		return "store"
	}
	if exe, err := findClaudeExecutable(); err == nil && sameWindowsPath(exe, storeAliasPath()) {
		// Not "standalone": the update-relaunch watcher keys on that, and it
		// reads versions from the standalone build's app-<version> folders.
		return "store, package AnthropicPBC.Claude through " + storeAliasName
	}
	return "standalone"
}
