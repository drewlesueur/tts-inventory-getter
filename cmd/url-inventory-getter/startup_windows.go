package main

import (
    "crypto/sha256"
    "errors"
    "fmt"
    "io"
    "os"
    "path/filepath"
    "strings"

    "golang.org/x/sys/windows"
    "golang.org/x/sys/windows/registry"
)

const runKey = `Software\Microsoft\Windows\CurrentVersion\Run`

type profile struct {
    id, dir, executable string
    preferences registry.Key
}

// One schedule per issuing server and dealership, even after a new download.
// The assignment stays in the EXE. No credentials go in registry values.
func openProfile(a assignment) (profile, error) {
    var p profile
    root, err := os.UserCacheDir()
    if err != nil { return p, err }
    digest := sha256.Sum256([]byte(a.Origin+"\x00"+a.dealer))
    p.id = fmt.Sprintf("TTSInventory-%x", digest[:12])
    p.dir = filepath.Join(root, "TapToSign", p.id)
    if err := os.MkdirAll(p.dir, 0700); err != nil { return p, err }
    p.executable, err = os.Executable()
    if err != nil { return p, err }
    p.preferences, _, err = registry.CreateKey(registry.CURRENT_USER, `Software\TapToSign\`+p.id, registry.QUERY_VALUE|registry.SET_VALUE)
    return p, err
}

func (p profile) startsAtLogin() (bool, error) {
    key, err := registry.OpenKey(registry.CURRENT_USER, runKey, registry.QUERY_VALUE)
    if errors.Is(err, registry.ErrNotExist) { return false, nil }
    if err != nil { return false, err }
    defer key.Close()
    value, _, err := key.GetStringValue(p.id)
    if errors.Is(err, registry.ErrNotExist) { return false, nil }
    return value != "", err
}

func (p profile) setLogin(on bool) error {
    key, _, err := registry.CreateKey(registry.CURRENT_USER, runKey, registry.SET_VALUE)
    if err != nil { return err }
    defer key.Close()
    if !on {
        if err := key.DeleteValue(p.id); err != nil && !errors.Is(err, registry.ErrNotExist) { return err }
        return nil
    }
    // Keep a stable user-local copy including the personalized overlay.
    // The user can then remove the original download.
    installed := filepath.Join(p.dir, "tts_inventory_getter.exe")
    if !strings.EqualFold(installed, p.executable) {
        err := writeAtomically(installed, func(out *os.File) error {
            in, err := os.Open(p.executable)
            if err != nil { return err }
            defer in.Close()
            _, err = io.Copy(out, in)
            return err
        })
        if err != nil { return err }
    }
    return key.SetStringValue(p.id, `"`+installed+`" -login`)
}

func writeAtomically(path string, write func(*os.File) error) error {
    file, err := os.CreateTemp(filepath.Dir(path), ".inventory-*.tmp")
    if err != nil {
        return err
    }
    defer os.Remove(file.Name())
    err = write(file)
    if err == nil {
        err = file.Sync()
    }
    closeErr := file.Close()
    if err != nil {
        return err
    }
    if closeErr != nil {
        return closeErr
    }
    return windows.MoveFileEx(windows.StringToUTF16Ptr(file.Name()), windows.StringToUTF16Ptr(path), windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH)
}

func settingsLock(dir string) (windows.Handle, error) {
    return windows.CreateFile(windows.StringToUTF16Ptr(filepath.Join(dir, "instance.lock")), windows.GENERIC_READ|windows.GENERIC_WRITE,
        0, nil, windows.OPEN_ALWAYS, windows.FILE_ATTRIBUTE_NORMAL, 0)
}
