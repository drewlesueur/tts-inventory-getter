package api

import (
    "bytes"
    "net/http/httptest"
    "os"
    "path/filepath"
    "testing"

    "github.com/drewlesueur/tts-inventory-getter/internal/config"
)

func TestWindowsTemplateCapability(t *testing.T) {
    for _, tc := range []struct{name, variable, want string}{
        {"single","GETTER_TEST_LEGACY_EXE",""},
        {"both","GETTER_TEST_EXE","2"},
    } {
        t.Run(tc.name,func(t *testing.T) {
            path := os.Getenv(tc.variable)
            if path == "" {
                path = filepath.Join(t.TempDir(),"template.exe")
                data := append([]byte("MZ"),make([]byte,(64<<10)-8)...)
                if tc.want != "" { data = append(data,`json:"secondaryToken,omitempty"`...) }
                if err := os.WriteFile(path,data,0600); err != nil { t.Fatal(err) }
            }
            t.Setenv("WINDOWS_GETTER_TEMPLATE",path)
            template,err := os.ReadFile(path)
            if err != nil { t.Fatal(err) }
            s := &Server{cfg:config.Config{ServiceKey:"fixture"}}
            w := httptest.NewRecorder()
            s.windowsDownload(w,httptest.NewRequest("GET","/v1/scrape/windows",nil))
            if w.Code != 200 || !bytes.Equal(w.Body.Bytes(),template) || w.Header().Get("X-TTS-Windows-Pages") != tc.want {
                t.Fatalf("unexpected template response: HTTP %d, pages %q",w.Code,w.Header().Get("X-TTS-Windows-Pages"))
            }
        })
    }
}
