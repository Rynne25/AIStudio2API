package chromeauth

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDebugAddressSkipsElectronIDEAndWebViewHosts(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "DevToolsActivePort"), []byte("49009\n/devtools/browser/test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		args []string
		want string
	}{
		{
			name: "antigravity with DevToolsActivePort",
			args: []string{`C:\Users\Test\AppData\Local\Programs\Antigravity\Antigravity.exe`, "--type=renderer", "--remote-debugging-port=0", "--user-data-dir=" + dir},
			want: "",
		},
		{
			name: "vscode explicit port",
			args: []string{`C:\Program Files\Microsoft VS Code\Code.exe`, "--remote-debugging-port=9333"},
			want: "",
		},
		{
			name: "webview2 explicit port",
			args: []string{`C:\Program Files (x86)\Microsoft\EdgeWebView\Application\msedgewebview2.exe`, "--remote-debugging-port=9222"},
			want: "",
		},
		{
			name: "chrome explicit port",
			args: []string{`C:\Program Files\Google\Chrome\Application\chrome.exe`, "--remote-debugging-port=9222"},
			want: "127.0.0.1:9222",
		},
		{
			name: "brave explicit port",
			args: []string{`C:\Program Files\BraveSoftware\Brave-Browser\Application\brave.exe`, "--remote-debugging-port=9223"},
			want: "127.0.0.1:9223",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := debugAddress(tc.args); got != tc.want {
				t.Fatalf("debugAddress(%v) = %q, want %q", tc.args, got, tc.want)
			}
		})
	}
}
