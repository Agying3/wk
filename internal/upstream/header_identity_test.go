package upstream

import (
	"bytes"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/device"
)

func TestDesktopIdentityFollowsAccountPlatformAndRegion(t *testing.T) {
	for _, tc := range []struct {
		name, domain, platform, product, version string
		mac                                      bool
	}{
		{"cn-windows", "www.workbuddy.cn", "windows", "WorkBuddy", "5.11.3", false},
		{"cn-mac", "www.workbuddy.cn", "macos", "WorkBuddy", "5.11.3", true},
		{"global-windows", "www.workbuddy.ai", "windows", "workbuddy-ai", "5.11.7", false},
		{"global-mac", "www.workbuddy.ai", "macos", "workbuddy-ai", "5.11.7", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &auth.Auth{UID: "fixture-account", Domain: tc.domain}
			if tc.mac {
				a.DeviceProfile = device.Profile{Platform: "macos"}
			}
			c := &Client{ClientSettings: DefaultClientSettings()}
			for _, family := range []struct {
				name, path string
				apply      func(*http.Request, *auth.Auth)
			}{
				{"common", "/v3/config", c.commonHeaders},
				{"chat", "/v2/chat/completions", c.chatHeaders},
				{"refresh", "/v2/plugin/auth/token/refresh", c.refreshHeaders},
				{"billing", "/v2/billing/meter/get-user-resource", c.billingHeaders},
				{"resource", resourceSummaryAPI, c.billingHeaders},
			} {
				req, _ := http.NewRequest(http.MethodPost, "https://example.test"+family.path, strings.NewReader("{}"))
				family.apply(req, a)
				if req.Header.Get("X-Client-Version") != tc.version || req.Header.Get("X-Client-Platform") != tc.platform || req.Header.Get("X-Client-Product") != tc.product {
					t.Errorf("%s identity does not match the account", family.name)
				}
				for _, name := range []string{"X-Device-Token", "Origin", "Referer", "X-Machine-ID", "X-Session-ID"} {
					if req.Header.Get(name) != "" {
						t.Errorf("%s unexpectedly adds %s", family.name, name)
					}
				}
			}
		})
	}
}

func TestDesktopIdentityHonorsVersionOverridesAndLegacyOptOut(t *testing.T) {
	c := &Client{ClientSettings: DefaultClientSettings()}
	c.ClientVersionCN, c.ClientVersionGlobal, c.CLIVersion = "6.0.1", "6.0.2", "3.1.0"
	for _, tc := range []struct{ domain, version string }{{"www.workbuddy.cn", "6.0.1"}, {"www.workbuddy.ai", "6.0.2"}} {
		a := &auth.Auth{UID: "fixture-account", Domain: tc.domain}
		req, _ := http.NewRequest(http.MethodPost, "https://example.test/v2/chat/completions", nil)
		c.chatHeaders(req, a)
		if req.Header.Get("X-Client-Version") != tc.version || req.Header.Get("X-IDE-Version") != tc.version || !strings.Contains(req.Header.Get("User-Agent"), "CLI/3.1.0") {
			t.Fatal("explicit version overrides diverged")
		}
	}
	c.ClientVersionCN, c.ClientVersionGlobal, c.CLIVersion = "", "", ""
	for _, tc := range []struct{ domain, version string }{{"www.workbuddy.cn", "5.11.3"}, {"www.workbuddy.ai", "5.11.7"}} {
		req, _ := http.NewRequest(http.MethodPost, "https://example.test/v2/chat/completions", nil)
		c.chatHeaders(req, &auth.Auth{UID: "fixture-account", Domain: tc.domain})
		if req.Header.Get("X-Client-Version") != tc.version || !strings.Contains(req.Header.Get("User-Agent"), "CLI/2.176.0") {
			t.Fatal("empty version override did not use the regional default")
		}
	}
	for _, profile := range []string{"", "legacy"} {
		c.HeaderProfile = profile
		req, _ := http.NewRequest(http.MethodPost, "https://example.test/v2/chat/completions", nil)
		c.chatHeaders(req, &auth.Auth{UID: "fixture-account"})
		for _, key := range []string{"X-Client-Version", "X-Client-Platform", "X-Client-Product", "X-Device-Token"} {
			if req.Header.Get(key) != "" {
				t.Errorf("%s profile adds %s", profile, key)
			}
		}
	}
}

func TestDesktopIdentityDoesNotExpandWebAndMiniProgramHeaders(t *testing.T) {
	c := &Client{ClientSettings: DefaultClientSettings()}
	a := &auth.Auth{UID: "fixture-account", Domain: "www.workbuddy.ai", DeviceProfile: device.Profile{Platform: "macos"}}
	for _, platform := range []string{"web", "miniprogram"} {
		req, _ := http.NewRequest(http.MethodGet, "https://example.test/activity/growth/tasks", nil)
		if platform == "web" {
			c.applyWebHeaders(req, a, req.URL.Path, "")
		} else {
			c.applyMPHeaders(req, a, req.URL.Path)
		}
		if req.Header.Get("X-Client-Platform") != platform {
			t.Fatalf("%s platform was replaced by a desktop identity", platform)
		}
		for _, name := range []string{"X-Client-Version", "X-Client-Product", "X-Device-Token"} {
			if req.Header.Get(name) != "" {
				t.Errorf("%s unexpectedly adds %s", platform, name)
			}
		}
	}
	minimal := &http.Request{Header: make(http.Header)}
	c.injectClientIdentityHeaders(minimal, a)
	if len(minimal.Header) != 3 {
		t.Fatal("identity helper adds unrelated desktop headers")
	}
	empty := &http.Request{}
	c.injectClientIdentityHeaders(empty, nil)
	if len(empty.Header) != 0 {
		t.Fatal("anonymous request received desktop identity")
	}
}

func TestDeviceTokenFilesAreOptionalAndAccountScoped(t *testing.T) {
	if deviceTokenFilename(auth.RegionCN, "fixture-account") != "bd15c43769b1c3c2905a2ddd009da270ba87b46a77a31097146717dfab15de82.token" {
		t.Fatal("token reference no longer uses SHA256(region + NUL + UID)")
	}
	dir := t.TempDir()
	c := &Client{ClientSettings: DefaultClientSettings()}
	c.DeviceTokenDirectory = dir
	cn := &auth.Auth{UID: "same-fixture-account", Domain: "www.workbuddy.cn"}
	global := &auth.Auth{UID: cn.UID, Domain: "www.workbuddy.ai"}
	cnName, globalName := deviceTokenFilename(auth.RegionCN, cn.UID), deviceTokenFilename(auth.RegionGlobal, global.UID)
	if cnName == globalName || len(cnName) != 70 || filepath.Base(cnName) != cnName || strings.Contains(cnName, cn.UID) {
		t.Fatal("token file names do not isolate region and account")
	}
	for name, value := range map[string]string{cnName: "dummy-cn-sdk-token\n", globalName: "dummy-global-sdk-token\r\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var logs bytes.Buffer
	oldWriter := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(oldWriter)
	req, _ := http.NewRequest(http.MethodPost, "https://example.test", nil)
	for _, tc := range []struct {
		account *auth.Auth
		want    string
	}{{cn, "dummy-cn-sdk-token"}, {global, "dummy-global-sdk-token"}, {&auth.Auth{UID: "no-sdk-token"}, ""}} {
		req.Header["x-device-token"] = []string{"dummy-stale-token"}
		c.injectClientIdentityHeaders(req, tc.account)
		if req.Header.Get("X-Device-Token") != tc.want || len(req.Header["x-device-token"]) != 0 {
			t.Fatal("token absent, wrong account, or retained from a prior account")
		}
	}
	config, err := json.Marshal(c.ClientSettings)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(config), "dummy-") || strings.Contains(logs.String(), "dummy-") {
		t.Fatal("device token leaked to config or logs")
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 2 {
		t.Fatal("optional lookup created a missing account token")
	}
	c.DeviceTokenDirectory = ""
	c.injectClientIdentityHeaders(req, cn)
	if req.Header.Get("X-Device-Token") != "" {
		t.Fatal("disabled token directory retained an old token")
	}
}

func TestDeviceTokenRejectsInvalidFilesAndInputs(t *testing.T) {
	for _, uid := range []string{"", "../escape", `..\escape`, "uid\r\nX-Bad: yes", " space", "é", strings.Repeat("x", 257)} {
		if deviceTokenFilename(auth.RegionCN, uid) != "" {
			t.Fatal("invalid account identity accepted")
		}
	}
	if deviceTokenFilename("all", "fixture") != "" {
		t.Fatal("non-account region accepted")
	}
	for _, value := range []string{"", " dummy", "dummy ", "dummy\r", "dummy\nsecond", "dummy\n\n", "dummy\x00token", "dummy\x7ftoken", "中文", strings.Repeat("x", maxDeviceTokenBytes+1)} {
		if parseDeviceToken([]byte(value)) != "" {
			t.Fatal("unsafe or oversized token accepted")
		}
	}
	for _, value := range []string{"dummy+/=_-.~token", "dummy+/=_-.~token\n", "dummy+/=_-.~token\r\n"} {
		if parseDeviceToken([]byte(value)) != "dummy+/=_-.~token" {
			t.Fatal("valid opaque token line rejected")
		}
	}
	c := &Client{ClientSettings: DefaultClientSettings()}
	for _, dir := range []string{"relative/path", "bad\x00dir", filepath.Join(t.TempDir(), "bad\nname")} {
		c.DeviceTokenDirectory = dir
		if c.ClientSettings.Validate() == nil {
			t.Fatal("invalid token directory accepted")
		}
	}
	dir := t.TempDir()
	c.DeviceTokenDirectory = dir
	a := &auth.Auth{UID: "fixture-account"}
	path := filepath.Join(dir, deviceTokenFilename(a.Region(), a.UID))
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if c.resolveDeviceToken(a) != "" {
		t.Fatal("directory accepted as a token")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, bytes.Repeat([]byte("x"), maxDeviceTokenBytes+3), 0600); err != nil {
		t.Fatal(err)
	}
	if c.resolveDeviceToken(a) != "" {
		t.Fatal("oversized file accepted")
	}
}

func TestDeviceTokenRejectsSymlink(t *testing.T) {
	dir, outside := t.TempDir(), filepath.Join(t.TempDir(), "outside.token")
	if err := os.WriteFile(outside, []byte("dummy-outside-sdk-token"), 0600); err != nil {
		t.Fatal(err)
	}
	a := &auth.Auth{UID: "fixture-account"}
	if err := os.Symlink(outside, filepath.Join(dir, deviceTokenFilename(a.Region(), a.UID))); err != nil {
		t.Skip("symlinks are unavailable on this test host")
	}
	c := &Client{ClientSettings: DefaultClientSettings()}
	c.DeviceTokenDirectory = dir
	if c.resolveDeviceToken(a) != "" {
		t.Fatal("symlink token reference was followed")
	}
}
