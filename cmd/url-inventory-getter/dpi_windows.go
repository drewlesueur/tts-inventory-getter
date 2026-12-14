package main

import (
    "unsafe"

    "golang.org/x/sys/windows"
)

var gdi32 = windows.NewLazySystemDLL("gdi32.dll")

// Keep the original 96-DPI geometry. Repeated moves between monitors must
// never compound rounding errors or recreate controls with unsaved state.
type controlLayout struct {
    handle, x, y, width, height uintptr
}

func enableNativeDPI() {
    // Set awareness before creating any windows, including error dialogs.
    perMonitor := user32.NewProc("SetProcessDpiAwarenessContext")
    if perMonitor.Find() == nil {
        const perMonitorV2 = ^uintptr(3) // DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2 (-4)
        if ok, _, _ := perMonitor.Call(perMonitorV2); ok != 0 { return }
    }
    user32.NewProc("SetProcessDPIAware").Call()
}

func windowDPI(hwnd uintptr) uintptr {
    getDPI := user32.NewProc("GetDpiForWindow")
    if getDPI.Find() == nil {
        if dpi, _, _ := getDPI.Call(hwnd); dpi != 0 { return dpi }
    }
    dc, _, _ := user32.NewProc("GetDC").Call(hwnd)
    if dc != 0 {
        defer user32.NewProc("ReleaseDC").Call(hwnd, dc)
        if dpi, _, _ := gdi32.NewProc("GetDeviceCaps").Call(dc, 88); dpi != 0 { return dpi } // LOGPIXELSX
    }
    return 96
}

func (u *desktopWindow) applyDPI(dpi, suggested uintptr) {
    if dpi == 0 { return }
    scale := func(n uintptr) uintptr { return (n*dpi + 48)/96 }
    // Match TapToSign Pi's Segoe UI font and ClearType quality.
    height := -int32(scale(14))
    font, _, _ := gdi32.NewProc("CreateFontW").Call(uintptr(height), 0, 0, 0, 400, 0, 0, 0,
        1, 0, 0, 5, 0, uintptr(unsafe.Pointer(winText("Segoe UI"))))
    old := u.font
    if font != 0 { u.font = font }

    // On WM_DPICHANGED, use the position and outer bounds supplied by Windows.
    const keepOrderAndFocus = 0x0004 | 0x0010 // SWP_NOZORDER | SWP_NOACTIVATE
    setPos := user32.NewProc("SetWindowPos")
    var bounds windows.Rect
    if suggested != 0 {
        user32.NewProc("CopyRect").Call(uintptr(unsafe.Pointer(&bounds)), suggested)
    }
    if bounds.Right > bounds.Left && bounds.Bottom > bounds.Top {
        setPos.Call(u.window, 0, uintptr(bounds.Left), uintptr(bounds.Top),
            uintptr(bounds.Right-bounds.Left), uintptr(bounds.Bottom-bounds.Top), keepOrderAndFocus)
    } else {
        setPos.Call(u.window, 0, 0, 0, scale(580), scale(344), keepOrderAndFocus|0x0002) // SWP_NOMOVE
    }
    for _, c := range u.controls {
        if u.font != 0 { send(c.handle, 0x0030, u.font, 1) } // WM_SETFONT
        setPos.Call(c.handle, 0, scale(c.x), scale(c.y), scale(c.width), scale(c.height), keepOrderAndFocus)
    }
    if old != 0 && old != u.font { gdi32.NewProc("DeleteObject").Call(old) }
}
