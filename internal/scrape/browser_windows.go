package scrape

import (
    "context"
    "errors"
    "os"
    "os/exec"
    "path/filepath"
    "syscall"
    "time"
)

// Windows serializes browser launches across copies under the same user.
// A zero sharing mode keeps the file exclusive until the handle closes.
func AcquireBrowserSlot(ctx context.Context) (func(bool), error) {
    dir, err := os.UserCacheDir()
    if err != nil { return nil, err }
    name, err := syscall.UTF16PtrFromString(filepath.Join(dir, "tts-inventory-browser.lock"))
    if err != nil { return nil, err }
    wait, cancel := context.WithTimeout(ctx, 10*time.Second)
    defer cancel()
    const sharingViolation = syscall.Errno(32)
    for {
        if err := wait.Err(); err != nil { return nil, err }
        handle, err := syscall.CreateFile(name, syscall.GENERIC_WRITE, 0, nil,
            syscall.OPEN_ALWAYS, syscall.FILE_ATTRIBUTE_NORMAL, 0)
        if err == nil {
            return func(bool) { syscall.CloseHandle(handle) }, nil
        }
        if !errors.Is(err, sharingViolation) { return nil, err }
        select {
        case <-wait.Done(): return nil, wait.Err()
        case <-time.After(50*time.Millisecond):
        }
    }
}

// Chrome is launched with CommandContext. Its allocator waits for exit
// before the browser lease is released. Unix process groups are unavailable.
func manageChildProcess(cmd *exec.Cmd) { cmd.WaitDelay = 2*time.Second }

func cleanChildProcessGroup(cmd *exec.Cmd) bool {
    return cmd == nil || cmd.Process == nil || cmd.ProcessState != nil
}

func browserCommandClean(ctx context.Context, cmd *exec.Cmd, runErr error) bool {
    return cleanChildProcessGroup(cmd) && ctx.Err() == nil && !errors.Is(runErr, exec.ErrWaitDelay)
}
