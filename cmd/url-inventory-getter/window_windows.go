package main

import (
    "context"
    "errors"
    "fmt"
    "os"
    "runtime"
    "strings"
    "time"
    "unsafe"

    "golang.org/x/sys/windows"
    "golang.org/x/sys/windows/registry"
)

const appVersion = "1.1.0"
const windowTitle = "TapToSign Inventory Getter v" + appVersion
const (
    runID = 101 + iota
    frequencyID
    startupID
    quitID // Keep this command ID stable so new downloads can quit older copies.
)

var intervals = []struct {
    label string
    minutes uint32
}{
    {"Manual only", 0}, {"Every 15 minutes", 15}, {"Every 30 minutes", 30},
    {"Every hour", 60}, {"Every 3 hours", 180}, {"Every 6 hours", 360},
    {"Every 12 hours", 720}, {"Every 24 hours", 1440},
}

// The Win32 window and instance lock follow the desktop Getter prototype.
const (
    wmDestroy = 0x0002
    wmClose = 0x0010
    wmTimer = 0x0113
    wmCommand = 0x0111
    wmDPIChanged = 0x02E0
)

var user32 = windows.NewLazySystemDLL("user32.dll")
var ui *desktopWindow

type windowClassEx struct {
    size, style uint32
    callback uintptr
    classExtra, windowExtra int32
    instance, icon, cursor, background uintptr
    menu, name *uint16
    smallIcon uintptr
}

type windowMessage struct {
    window uintptr
    message uint32
    wParam, lParam uintptr
    time uint32
    x, y int32
    private uint32
}

type desktopWindow struct {
    window, runNow, frequency, startup, status, nextLabel uintptr
    font uintptr
    controls []controlLayout
    profile profile
    assignment assignment
    interval int
    next, pullStarted time.Time
    cancel context.CancelFunc
    progress chan string
    done chan error
    stopping, quitting bool
}

func messageBox(owner uintptr, text string, flags uintptr) uintptr {
    choice, _, _ := user32.NewProc("MessageBoxW").Call(owner, uintptr(unsafe.Pointer(winText(text))), uintptr(unsafe.Pointer(winText(windowTitle))), flags)
    return choice
}

func main() {
    runtime.LockOSThread()
    enableNativeDPI()
    if err := runDesktop(); err != nil { messageBox(0, err.Error(), 0x10) }
}

// The existing window class identifies the dealership and issuing server.
// Ask it to run its normal Quit handler, including cancellation and browser
// cleanup. Wait for process exit so the installed sign-in EXE can be replaced.
func replaceRunningGetter(p profile) (windows.Handle, error) {
    deadline := time.Now().Add(30 * time.Second)
    for time.Now().Before(deadline) {
        lock, err := settingsLock(p.dir)
        if !errors.Is(err, windows.ERROR_SHARING_VIOLATION) { return lock, err }
        // Match the profile across versions, including copies with an unversioned title.
        existing, _, _ := user32.NewProc("FindWindowW").Call(uintptr(unsafe.Pointer(winText(p.id))), 0)
        if existing == 0 {
            // The other process may still be creating or destroying its window.
            time.Sleep(100 * time.Millisecond)
            continue
        }
        if enabled, _, _ := user32.NewProc("IsWindowEnabled").Call(existing); enabled == 0 {
            return 0, errors.New("Finish the prompt in the open Inventory Getter, then start this copy again.")
        }
        var pid uint32
        if _, err := windows.GetWindowThreadProcessId(windows.HWND(existing), &pid); err != nil { continue }
        process, err := windows.OpenProcess(windows.SYNCHRONIZE, false, pid)
        if err != nil { break }
        defer windows.CloseHandle(process)
        posted, _, _ := user32.NewProc("PostMessageW").Call(existing, wmCommand, quitID, 0)
        if posted == 0 { break }
        wait := time.Until(deadline)
        if wait <= 0 { break }
        result, err := windows.WaitForSingleObject(process, uint32(wait.Milliseconds()))
        if err != nil || result != windows.WAIT_OBJECT_0 { break }
        // Another simultaneous launch might already own the lock. Never
        // send Quit a second time or run two schedulers for the same profile.
        lock, err = settingsLock(p.dir)
        if errors.Is(err, windows.ERROR_SHARING_VIOLATION) { break }
        return lock, err
    }
    return 0, errors.New("Could not replace the previous Inventory Getter. Choose Quit in the open copy, then try again.")
}

func runDesktop() error {
    a, err := readAssignment()
    if err != nil { return err }
    p, err := openProfile(a)
    if err != nil { return err }
    defer p.preferences.Close()
    login := len(os.Args) == 2 && os.Args[1] == "-login"
    profileID := p.id
    lock, err := settingsLock(p.dir)
    if errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
        // A delayed login launch must not replace a newer manual launch.
        if login { return nil }
        lock, err = replaceRunningGetter(p)
    }
    if err != nil { return err }
    defer windows.CloseHandle(lock)
    instance, _, _ := windows.NewLazySystemDLL("kernel32.dll").NewProc("GetModuleHandleW").Call(0)
    cursor, _, _ := user32.NewProc("LoadCursorW").Call(0, 32512)
    // Use the same system dialog background as TapToSign Pi (COLOR_BTNFACE + 1).
    class := windowClassEx{callback: windows.NewCallback(windowProc), instance: instance, cursor: cursor, background: 16, name: windows.StringToUTF16Ptr(profileID)}
    class.size = uint32(unsafe.Sizeof(class))
    if registered, _, err := user32.NewProc("RegisterClassExW").Call(uintptr(unsafe.Pointer(&class))); registered == 0 {
        return err
    }
    ui = &desktopWindow{profile:p, assignment:a, progress:make(chan string, 16), done:make(chan error, 1)}
    minutes, _, err := p.preferences.GetIntegerValue("IntervalMinutes")
    if errors.Is(err, registry.ErrNotExist) {
        minutes = 360
    } else if err != nil {
        return err
    }
    for i, option := range intervals {
        if uint64(option.minutes) == minutes { ui.interval = i }
    }
    hwnd, _, err := user32.NewProc("CreateWindowExW").Call(0, uintptr(unsafe.Pointer(winText(profileID))), uintptr(unsafe.Pointer(winText(windowTitle))),
        0x00CA0000, 0x80000000, 0x80000000, 580, 404, 0, 0, instance, 0)
    if hwnd == 0 { return err }
    ui.window = hwnd
    defer func() {
        if ui.window != 0 { user32.NewProc("DestroyWindow").Call(hwnd) }
        if ui.font != 0 { gdi32.NewProc("DeleteObject").Call(ui.font) }
    }()
    if err := ui.createControls(); err != nil { return err }
    ui.applyDPI(windowDPI(hwnd), 0)
    show := uintptr(5)
    if login { show = 7 }
    user32.NewProc("ShowWindow").Call(hwnd, show)
    ui.initializeLogin(login)
    if timer, _, err := user32.NewProc("SetTimer").Call(hwnd, 1, 500, 0); timer == 0 { return err }
    if ui.interval != 0 {
        ui.startPull()
    } else {
        ui.schedule()
    }
    defer func() {
        if ui.cancel != nil {
            ui.cancel()
        }
    }()
    var message windowMessage
    for {
        result, _, err := user32.NewProc("GetMessageW").Call(uintptr(unsafe.Pointer(&message)), 0, 0, 0)
        if int32(result) == -1 {
            return err
        }
        if result == 0 {
            return nil
        }
        handled, _, _ := user32.NewProc("IsDialogMessageW").Call(hwnd, uintptr(unsafe.Pointer(&message)))
        if handled != 0 {
            continue
        }
        user32.NewProc("TranslateMessage").Call(uintptr(unsafe.Pointer(&message)))
        user32.NewProc("DispatchMessageW").Call(uintptr(unsafe.Pointer(&message)))
    }
}

func windowProc(window uintptr, msg uint32, wParam, lParam uintptr) uintptr {
    switch msg {
    case wmDPIChanged:
        if ui != nil && ui.window == window {
            ui.applyDPI(wParam & 0xffff, lParam)
            return 0
        }
    case wmCommand:
        id, event := int(wParam & 0xffff), wParam >> 16
        if id == frequencyID && event == 1 { // CBN_SELCHANGE
            ui.changeFrequency()
        } else if event == 0 {
            switch id {
            case runID:
                if ui.cancel == nil { ui.startPull() } else { ui.stopPull() }
            case startupID:
                checked, _, _ := user32.NewProc("SendMessageW").Call(ui.startup, 0xF0, 0, 0)
                ui.changeLogin(checked == 1)
            case quitID:
                if ui.cancel == nil {
                    user32.NewProc("DestroyWindow").Call(window)
                } else {
                    ui.quitting = true
                    ui.stopPull()
                }
            }
        }
        return 0
    case wmClose:
        // Keep the schedule visible on the taskbar. Quit explicitly stops it.
        user32.NewProc("ShowWindow").Call(window, 6)
        return 0
    case wmDestroy:
        ui.window = 0
        user32.NewProc("PostQuitMessage").Call(0)
        return 0
    case wmTimer:
        ui.tick()
        return 0
    }
    result, _, _ := user32.NewProc("DefWindowProcW").Call(window, uintptr(msg), wParam, lParam)
    return result
}

func (u *desktopWindow) createControls() error {
    pages := u.assignment.source
    if u.assignment.secondarySource != "" { pages += "\r\n"+u.assignment.secondarySource }
    u.control("STATIC", "Inventory pages from Scrape Settings", 0, 20, 8, 510, 20, 0)
    source := u.control("EDIT", pages, 0x810884, 20, 30, 520, 42, 0)
    u.control("STATIC", "Pull frequency", 0, 20, 86, 110, 23, 0)
    // CBS_DROPDOWNLIST without CBS_SORT keeps indices aligned with intervals.
    u.frequency = u.control("COMBOBOX", "", 0x00210003, 135, 82, 205, 245, frequencyID)
    for _, option := range intervals {
        user32.NewProc("SendMessageW").Call(u.frequency, 0x143, 0, uintptr(unsafe.Pointer(winText(option.label))))
    }
    send(u.frequency, 0x14E, uintptr(u.interval), 0)
    u.runNow = u.control("BUTTON", "Pull Now", 0x10000, 380, 78, 160, 32, runID)
    u.startup = u.control("BUTTON", "Start minimized when I sign in to Windows", 0x10003, 20, 121, 520, 25, startupID)
    // Read-only, wrapped status lines with scrolling for long URLs and errors.
    u.status = u.control("EDIT", "Ready to pull inventory.", 0x200844, 20, 164, 520, 104, 0)
    u.nextLabel = u.control("STATIC", "", 0, 20, 274, 520, 24, 0)
    u.control("STATIC", "Close minimizes this window. Quit stops scheduled pulls.", 0, 20, 318, 414, 24, 0)
    quit := u.control("BUTTON", "Quit", 0x10000, 450, 309, 90, 32, quitID)
    if source == 0 || u.frequency == 0 || u.runNow == 0 || u.startup == 0 || u.status == 0 || u.nextLabel == 0 || quit == 0 {
        return errors.New("Windows could not create the inventory controls.")
    }
    return nil
}

func (u *desktopWindow) control(class, caption string, style, x, y, width, height, id uintptr) uintptr {
    control, _, _ := user32.NewProc("CreateWindowExW").Call(0, uintptr(unsafe.Pointer(winText(class))), uintptr(unsafe.Pointer(winText(caption))), 0x50000000|style,
        x, y, width, height, u.window, id, 0, 0)
    if control != 0 {
        u.controls = append(u.controls, controlLayout{control, x, y, width, height})
    }
    return control
}

func send(hwnd, message, wParam, lParam uintptr) {
    user32.NewProc("SendMessageW").Call(hwnd, message, wParam, lParam)
}

func enable(hwnd uintptr, enabled bool) {
    value := uintptr(0)
    if enabled {
        value = 1
    }
    user32.NewProc("EnableWindow").Call(hwnd, value)
}

func winText(value string) *uint16 {
    return windows.StringToUTF16Ptr(strings.ReplaceAll(value, "\x00", ""))
}

func setText(hwnd uintptr, value string) {
    user32.NewProc("SetWindowTextW").Call(hwnd, uintptr(unsafe.Pointer(winText(value))))
}

func (u *desktopWindow) initializeLogin(login bool) {
    on, err := u.profile.startsAtLogin()
    if err != nil {
        messageBox(u.window, "Could not read Windows sign-in settings. "+err.Error(), 0x30)
        return
    }
    if on {
        send(u.startup, 0xF1, 1, 0)
        // Refresh the installed copy after the user launches a replacement download.
        if !login { u.changeLogin(true) }
        return
    }
    _, _, err = u.profile.preferences.GetIntegerValue("StartupConfigured")
    if !login && errors.Is(err, registry.ErrNotExist) {
        answer := messageBox(u.window, "Start Inventory Getter when you sign in to Windows?\n\nThis saves a private copy under your Windows profile and starts it minimized. You can turn this off in Inventory Getter.", 0x24)
        if answer == 6 { u.changeLogin(true) }
        if answer == 7 { u.changeLogin(false) }
    }
}

func (u *desktopWindow) changeLogin(on bool) {
    if err := u.profile.setLogin(on); err != nil {
        messageBox(u.window, "Could not update sign-in startup. "+err.Error(), 0x30)
        on, _ = u.profile.startsAtLogin()
    } else if err := u.profile.preferences.SetDWordValue("StartupConfigured", 1); err != nil {
        messageBox(u.window, "Windows updated startup but could not save your preference. "+err.Error(), 0x30)
    }
    checked := uintptr(0)
    if on { checked = 1 }
    send(u.startup, 0xF1, checked, 0)
}

func (u *desktopWindow) changeFrequency() {
    index, _, _ := user32.NewProc("SendMessageW").Call(u.frequency, 0x147, 0, 0)
    if index >= uintptr(len(intervals)) { return }
    if err := u.profile.preferences.SetDWordValue("IntervalMinutes", intervals[index].minutes); err != nil {
        send(u.frequency, 0x14E, uintptr(u.interval), 0)
        messageBox(u.window, "Could not save pull frequency. "+err.Error(), 0x30)
        return
    }
    u.interval = int(index)
    if u.cancel == nil { u.schedule() }
}

func (u *desktopWindow) schedule() {
    u.next = time.Time{}
    minutes := intervals[u.interval].minutes
    if minutes == 0 {
        setText(u.nextLabel, "Automatic pulls are off. Choose Pull Now to update inventory.")
        return
    }
    u.next = time.Now().Add(time.Duration(minutes)*time.Minute)
    setText(u.nextLabel, "Next pull    "+u.next.Format("Mon, Jan 2 at 3:04 PM"))
}

// Only the UI thread changes schedule state. A manual pull resets the same
// timer as an automatic one, and the next interval starts after completion.
func (u *desktopWindow) startPull() {
    if u.cancel != nil || u.quitting { return }
    timeout := time.Hour
    if u.assignment.secondarySource != "" { timeout *= 2 }
    ctx, cancel := context.WithTimeout(context.Background(), timeout)
    u.cancel = cancel
    setText(u.runNow, "Stop Pull")
    setText(u.status, "Checking settings…\r\n"+u.assignment.source)
    u.pullStarted = time.Now()
    setText(u.nextLabel, "Elapsed time    0:00")
    go func() {
        u.done <- u.assignment.pull(ctx, func(text string) {
            select {
            case u.progress <- text:
            case <-ctx.Done():
            }
        })
    }()
}

func (u *desktopWindow) stopPull() {
    if u.cancel == nil || u.stopping { return }
    u.stopping = true
    enable(u.runNow, false)
    // Keep the active URL visible until the worker reports the outcome.
    setText(u.runNow, "Stopping…")
    u.cancel()
}

func (u *desktopWindow) tick() {
    if u.cancel == nil {
        if !u.next.IsZero() && !time.Now().Before(u.next) { u.startPull() }
        return
    }
    elapsed := int(time.Since(u.pullStarted).Seconds())
    setText(u.nextLabel, fmt.Sprintf("Elapsed time    %d:%02d", elapsed/60, elapsed%60))
    // A buffered result can arrive before the last UI update is displayed.
    for {
        select {
        case text := <-u.progress:
            if !u.stopping { setText(u.status, text) }
        case err := <-u.done:
            u.cancel()
            u.cancel = nil
            if u.quitting {
                user32.NewProc("DestroyWindow").Call(u.window)
                return
            }
            for len(u.progress) > 0 { setText(u.status, <-u.progress) }
            if u.stopping && err == nil {
                pages := u.assignment.source
                if u.assignment.secondarySource != "" { pages += "\r\n"+u.assignment.secondarySource }
                setText(u.status, "Inventory was saved before the pull could be stopped.\r\n"+pages)
            } else if err != nil {
                setText(u.status, fmt.Sprintf("%s  %s", time.Now().Format("3:04 PM"), err))
            }
            u.stopping = false
            setText(u.runNow, "Pull Now")
            enable(u.runNow, true)
            u.schedule()
            return
        default:
            return
        }
    }
}
