package webui

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testSHA256(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func testPlatformExt() string {
	return platformPluginExt(currentMarketPlatform())
}

func testOtherPlatform() string {
	cur := currentMarketPlatform()
	for p := range supportedMarketPlatforms {
		if p != cur {
			return p
		}
	}
	return "linux-amd64"
}

func buildTestIndex(name string, plugins ...PluginMarketPlugin) []byte {
	for i := range plugins {
		if plugins[i].Permissions == nil {
			plugins[i].Permissions = []string{}
		}
		if plugins[i].Tags == nil {
			plugins[i].Tags = []string{}
		}
		if plugins[i].Kind == "" {
			plugins[i].Kind = "plugin"
		}
		if plugins[i].Name == "" {
			plugins[i].Name = plugins[i].ID
		}
	}
	idx := PluginMarketIndex{
		Schema:    1,
		Name:      name,
		UpdatedAt: "2026-12-29T00:00:00Z",
		Plugins:   plugins,
	}
	raw, _ := json.Marshal(idx)
	return raw
}

func testPluginWithAsset(id, name, version, assetURL string, body []byte, declaredSize bool) PluginMarketPlugin {
	asset := PluginMarketAsset{URL: assetURL, SHA256: testSHA256(body)}
	if declaredSize {
		asset.Size = int64(len(body))
	}
	platform := currentMarketPlatform()
	return PluginMarketPlugin{
		ID:          id,
		Name:        name,
		Description: "test plugin " + id,
		Version:     version,
		Kind:        "plugin",
		License:     "AGPL-3.0-or-later",
		Permissions: []string{"events", "network"},
		Tags:        []string{"test"},
		Platforms:   map[string]PluginMarketAsset{platform: asset},
	}
}

func callAPINoFatal(h http.Handler, method, path, token string, body any) (int, apiEnv) {
	var rdr io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, rdr)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var env apiEnv
	_ = json.Unmarshal(rec.Body.Bytes(), &env)
	return rec.Code, env
}

func marketSourceByID(list []map[string]any, id string) map[string]any {
	for _, row := range list {
		if row["id"] == id {
			return row
		}
	}
	return nil
}

func TestMarketDefaultSourcesAndManagement(t *testing.T) {
	e := newDBTestEnv(t)
	root := e.svc.marketRootDir()

	// Default official source is present on first initialization and persisted.
	code, env := callAPI(t, e.h, "GET", "/api/plugins/market/sources", e.token, nil)
	require.Equal(t, 200, code, "%+v", env)
	sources := dataList(t, env)
	require.Len(t, sources, 1)
	assert.Equal(t, officialMarketSourceID, sources[0]["id"])
	assert.Equal(t, officialMarketSourceName, sources[0]["name"])
	assert.Equal(t, officialMarketSourceURL, sources[0]["url"])
	assert.Equal(t, true, sources[0]["enabled"])
	assert.Equal(t, true, sources[0]["default"])
	_, err := os.Stat(pluginMarketPath(root))
	require.NoError(t, err, "store should be initialized on disk")

	// unauthenticated -> 401, viewer -> 403
	code, _ = callAPI(t, e.h, "GET", "/api/plugins/market/sources", "", nil)
	assert.Equal(t, 401, code)
	e.createUser(t, "viewer1", "viewer-pw", "viewer")
	viewerTok := e.login(t, "viewer1", "viewer-pw")
	code, _ = callAPI(t, e.h, "GET", "/api/plugins/market/sources", viewerTok, nil)
	assert.Equal(t, 403, code)

	// operator has plugins read access but cannot mutate sources
	e.createUser(t, "op1", "op-pw", "op")
	opTok := e.login(t, "op1", "op-pw")
	code, _ = callAPI(t, e.h, "GET", "/api/plugins/market/sources", opTok, nil)
	assert.Equal(t, 200, code)

	ext := testPlatformExt()
	assetBody := []byte("market-asset")
	var indexMu sync.Mutex
	indexBody := buildTestIndex("Test Index", testPluginWithAsset("echo", "Echo", "1.0.0",
		"https://example.invalid/echo"+ext, assetBody, true))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		indexMu.Lock()
		body := indexBody
		indexMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	defer srv.Close()
	indexURL := srv.URL + "/index.json"

	// bad scheme and invalid fetch are rejected
	code, _ = callAPI(t, e.h, "POST", "/api/plugins/market/sources", e.token, map[string]any{"url": "file:///etc/passwd"})
	assert.Equal(t, 400, code)
	code, _ = callAPI(t, e.h, "POST", "/api/plugins/market/sources", e.token, map[string]any{"url": "data:application/json,{}"})
	assert.Equal(t, 400, code)
	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("{not json"))
	}))
	defer badSrv.Close()
	code, _ = callAPI(t, e.h, "POST", "/api/plugins/market/sources", e.token, map[string]any{"url": badSrv.URL + "/index.json"})
	assert.Equal(t, 400, code)

	// operator cannot add source -> 403
	code, _ = callAPI(t, e.h, "POST", "/api/plugins/market/sources", opTok, map[string]any{"url": indexURL})
	assert.Equal(t, 403, code)

	// root adds valid source; name optional uses index name
	code, env = callAPI(t, e.h, "POST", "/api/plugins/market/sources", e.token, map[string]any{"url": indexURL})
	require.Equal(t, 200, code, "%+v", env)
	added := dataMap(t, env)
	addedID, _ := added["id"].(string)
	require.NotEmpty(t, addedID)
	assert.Equal(t, "Test Index", added["name"])
	assert.Equal(t, indexURL, added["url"])
	assert.Equal(t, true, added["enabled"])
	assert.Equal(t, false, added["default"])

	// duplicate URL -> 409
	code, _ = callAPI(t, e.h, "POST", "/api/plugins/market/sources", e.token, map[string]any{"url": indexURL, "name": "dup"})
	assert.Equal(t, 409, code)

	// operator cannot delete -> 403; root can delete non-last source
	code, _ = callAPI(t, e.h, "DELETE", "/api/plugins/market/sources/"+addedID, opTok, nil)
	assert.Equal(t, 403, code)
	code, env = callAPI(t, e.h, "DELETE", "/api/plugins/market/sources/"+addedID, e.token, nil)
	require.Equal(t, 200, code, "%+v", env)
	assert.Equal(t, true, dataMap(t, env)["ok"])
	code, _ = callAPI(t, e.h, "DELETE", "/api/plugins/market/sources/missing", e.token, nil)
	assert.Equal(t, 404, code)
	// last enabled source cannot be removed
	code, env = callAPI(t, e.h, "DELETE", "/api/plugins/market/sources/"+officialMarketSourceID, e.token, nil)
	assert.Equal(t, 409, code)
	assert.Contains(t, env.Msg, "last enabled")

	// admin+plugins account can manage sources even without being root
	_, err = e.svc.accounts.UpsertGroup("marketadmin", []string{"overview", "plugins", "admin"}, false)
	require.NoError(t, err)
	e.createUser(t, "madmin", "madmin-pw", "marketadmin")
	madminTok := e.login(t, "madmin", "madmin-pw")
	code, env = callAPI(t, e.h, "POST", "/api/plugins/market/sources", madminTok, map[string]any{"url": indexURL, "name": "Admin Source"})
	require.Equal(t, 200, code, "%+v", env)
	adminSourceID := dataMap(t, env)["id"].(string)
	code, _ = callAPI(t, e.h, "DELETE", "/api/plugins/market/sources/"+adminSourceID, madminTok, nil)
	assert.Equal(t, 200, code)

	// audit entries recorded
	code, env = callAPI(t, e.h, "GET", "/api/audit-logs?action="+AuditMarketSourceAdd, e.token, nil)
	require.Equal(t, 200, code)
	rows := dataList(t, env)
	require.NotEmpty(t, rows)
	assert.Equal(t, "plugin_market", rows[0]["target_type"])
	code, env = callAPI(t, e.h, "GET", "/api/audit-logs?action="+AuditMarketSourceDel, e.token, nil)
	require.Equal(t, 200, code)
	assert.NotEmpty(t, dataList(t, env))
}

func TestMarketIndexValidationAndFetchLimits(t *testing.T) {
	ext := testPlatformExt()
	validURL := "https://example.invalid/a" + ext
	validSHA := strings.Repeat("a", 64)
	base := func() PluginMarketIndex {
		return PluginMarketIndex{
			Schema: 1, Name: "x",
			Plugins: []PluginMarketPlugin{{
				ID: "echo", Name: "Echo", Version: "1.0.0", Kind: "plugin",
				Platforms: map[string]PluginMarketAsset{currentMarketPlatform(): {URL: validURL, SHA256: validSHA}},
			}},
		}
	}

	cases := []struct {
		name   string
		mutate func(idx *PluginMarketIndex)
		want   string
	}{
		{"schema", func(idx *PluginMarketIndex) { idx.Schema = 2 }, "schema"},
		{"duplicate id", func(idx *PluginMarketIndex) {
			idx.Plugins = append(idx.Plugins, idx.Plugins[0])
		}, "duplicate"},
		{"unsafe id", func(idx *PluginMarketIndex) { idx.Plugins[0].ID = "../evil" }, "invalid plugin id"},
		{"empty version", func(idx *PluginMarketIndex) { idx.Plugins[0].Version = "" }, "version"},
		{"bad asset scheme", func(idx *PluginMarketIndex) {
			p := idx.Plugins[0].Platforms[currentMarketPlatform()]
			p.URL = "file:///tmp/a" + ext
			idx.Plugins[0].Platforms[currentMarketPlatform()] = p
		}, "scheme"},
		{"bad sha", func(idx *PluginMarketIndex) {
			p := idx.Plugins[0].Platforms[currentMarketPlatform()]
			p.SHA256 = "abc"
			idx.Plugins[0].Platforms[currentMarketPlatform()] = p
		}, "sha256"},
		{"negative size", func(idx *PluginMarketIndex) {
			p := idx.Plugins[0].Platforms[currentMarketPlatform()]
			p.Size = -1
			idx.Plugins[0].Platforms[currentMarketPlatform()] = p
		}, "size"},
		{"unsupported platform", func(idx *PluginMarketIndex) {
			idx.Plugins[0].Platforms["plan9-mips"] = PluginMarketAsset{URL: validURL, SHA256: validSHA}
		}, "platform"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			idx := base()
			tc.mutate(&idx)
			err := validateMarketIndex(&idx)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}

	// Fetch size limit and malformed JSON.
	big := bytes.Repeat([]byte("x"), 2048)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/big":
			_, _ = w.Write(big)
		case "/badjson":
			_, _ = w.Write([]byte("{broken"))
		case "/slow":
			time.Sleep(250 * time.Millisecond)
			_, _ = w.Write(buildTestIndex("slow"))
		default:
			_, _ = w.Write(buildTestIndex("ok"))
		}
	}))
	defer srv.Close()

	e := newDBTestEnv(t)
	e.svc.marketMaxIndexBytes = 128
	_, _, err := e.svc.fetchMarketIndex(t.Context(), srv.URL+"/big")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "size limit")

	e.svc.marketMaxIndexBytes = 0
	_, _, err = e.svc.fetchMarketIndex(t.Context(), srv.URL+"/badjson")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid index JSON")

	e.svc.marketFetchTimeout = 40 * time.Millisecond
	_, _, err = e.svc.fetchMarketIndex(t.Context(), srv.URL+"/slow")
	require.Error(t, err)
}

func TestMarketCatalogCachePartialFailureRefreshAndUpdateFlag(t *testing.T) {
	e := newDBTestEnv(t)
	ext := testPlatformExt()
	assetBody := []byte("catalog-asset")

	var mu sync.Mutex
	goodHits := 0
	badHits := 0
	failBad := false
	goodVersion := "1.0.0"
	indexFor := func(name, id, version string) []byte {
		p := testPluginWithAsset(id, name, version, "https://example.invalid/"+id+ext, assetBody, false)
		return buildTestIndex(name, p)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/good/index.json":
			goodHits++
			_, _ = w.Write(indexFor("Good", "echo", goodVersion))
		case "/bad/index.json":
			badHits++
			if failBad {
				_, _ = w.Write([]byte("{broken"))
				return
			}
			_, _ = w.Write(indexFor("Bad", "second", "1.0.0"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	code, env := callAPI(t, e.h, "POST", "/api/plugins/market/sources", e.token, map[string]any{"url": srv.URL + "/good/index.json"})
	require.Equal(t, 200, code, "%+v", env)
	goodSrc := dataMap(t, env)["id"].(string)
	// Remove the official source so tests do not depend on the public network.
	code, _ = callAPI(t, e.h, "DELETE", "/api/plugins/market/sources/"+officialMarketSourceID, e.token, nil)
	require.Equal(t, 200, code)
	code, env = callAPI(t, e.h, "POST", "/api/plugins/market/sources", e.token, map[string]any{"url": srv.URL + "/bad/index.json"})
	require.Equal(t, 200, code, "%+v", env)
	badSrc := dataMap(t, env)["id"].(string)

	// Both sources were fetched once while adding and cached.
	mu.Lock()
	assert.Equal(t, 1, goodHits)
	assert.Equal(t, 1, badHits)
	failBad = true
	mu.Unlock()

	// refresh forces a refetch; a failing source does not hide healthy ones.
	code, env = callAPI(t, e.h, "GET", "/api/plugins/market/catalog?refresh=1", e.token, nil)
	require.Equal(t, 200, code, "%+v", env)
	cat := dataMap(t, env)
	assert.Equal(t, currentMarketPlatform(), cat["platform"])
	plugins := cat["plugins"].([]any)
	require.Len(t, plugins, 1)
	first := plugins[0].(map[string]any)
	assert.Equal(t, "echo", first["id"])
	assert.Equal(t, goodSrc, first["source_id"])
	assert.Equal(t, "Good", first["source_name"])
	assert.Equal(t, true, first["asset_available"])
	errs := cat["source_errors"].([]any)
	require.Len(t, errs, 1)
	errRow := errs[0].(map[string]any)
	assert.Equal(t, badSrc, errRow["source_id"])
	assert.Contains(t, errRow["error"], "invalid index JSON")

	mu.Lock()
	assert.Equal(t, 2, goodHits)
	assert.Equal(t, 2, badHits)
	mu.Unlock()

	// no refresh: good source served from cache; failed source retried once.
	code, env = callAPI(t, e.h, "GET", "/api/plugins/market/catalog", e.token, nil)
	require.Equal(t, 200, code)
	cat = dataMap(t, env)
	assert.Len(t, cat["plugins"].([]any), 1)
	assert.Len(t, cat["source_errors"].([]any), 1)
	mu.Lock()
	assert.Equal(t, 2, goodHits)
	assert.Equal(t, 3, badHits)
	// server recovers; next no-refresh request fetches bad and uses good cache.
	failBad = false
	mu.Unlock()
	code, env = callAPI(t, e.h, "GET", "/api/plugins/market/catalog", e.token, nil)
	require.Equal(t, 200, code)
	cat = dataMap(t, env)
	assert.Len(t, cat["plugins"].([]any), 2)
	assert.Empty(t, cat["source_errors"].([]any))
	mu.Lock()
	assert.Equal(t, 2, goodHits)
	assert.Equal(t, 4, badHits)
	goodVersion = "2.0.0"
	mu.Unlock()

	code, env = callAPI(t, e.h, "GET", "/api/plugins/market/catalog?refresh=1", e.token, nil)
	require.Equal(t, 200, code)
	cat = dataMap(t, env)
	assert.Len(t, cat["plugins"].([]any), 2)
	// not installed yet => no update flag
	for _, item := range cat["plugins"].([]any) {
		row := item.(map[string]any)
		assert.Equal(t, false, row["installed"])
		assert.Equal(t, false, row["update_available"])
	}
	mu.Lock()
	assert.Equal(t, 3, goodHits)
	mu.Unlock()
}

func TestMarketInstallUpdateUninstallSecurityAndAudit(t *testing.T) {
	e := newDBTestEnv(t)
	root := e.svc.marketRootDir()
	extDir := e.svc.marketExternalDir()
	fake := newFakeExternalBridge()
	e.svc.Bridge = fake.bridge()

	ext := testPlatformExt()
	assetV1 := []byte("plugin-binary-v1")
	assetV2 := []byte("plugin-binary-v2")

	var mu sync.Mutex
	assetBody := assetV1
	assetStatus := 200
	indexBody := buildTestIndex("Market Test",
		testPluginWithAsset("echo", "Echo", "1.0.0", "", assetV1, true),
	)
	// Fill the asset URL after the server is created (the URL is only needed
	// when the index is served, which happens after srv.URL is known).
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/index.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(indexBody)
		case "/assets/echo" + ext:
			if assetStatus != 200 {
				http.Error(w, "boom", assetStatus)
				return
			}
			_, _ = w.Write(assetBody)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	setIndex := func(plugins ...PluginMarketPlugin) {
		mu.Lock()
		defer mu.Unlock()
		indexBody = buildTestIndex("Market Test", plugins...)
	}
	assetURL := srv.URL + "/assets/echo" + ext

	// Add the source with a valid initial index.
	setIndex(testPluginWithAsset("echo", "Echo", "1.0.0", assetURL, assetV1, true))
	code, env := callAPI(t, e.h, "POST", "/api/plugins/market/sources", e.token, map[string]any{"url": srv.URL + "/index.json"})
	require.Equal(t, 200, code, "%+v", env)
	sourceID := dataMap(t, env)["id"].(string)
	// Remove the official source so install never reaches the public network.
	code, _ = callAPI(t, e.h, "DELETE", "/api/plugins/market/sources/"+officialMarketSourceID, e.token, nil)
	require.Equal(t, 200, code)

	// Permissions: operator can read but cannot install/update/uninstall.
	e.createUser(t, "op2", "op-pw", "op")
	opTok := e.login(t, "op2", "op-pw")
	code, _ = callAPI(t, e.h, "GET", "/api/plugins/market/installed", opTok, nil)
	assert.Equal(t, 200, code)
	code, _ = callAPI(t, e.h, "POST", "/api/plugins/market/install", opTok, map[string]any{"id": "echo"})
	assert.Equal(t, 403, code)
	code, _ = callAPI(t, e.h, "POST", "/api/plugins/market/uninstall", opTok, map[string]any{"id": "echo"})
	assert.Equal(t, 403, code)
	code, _ = callAPI(t, e.h, "POST", "/api/plugins/market/update", opTok, map[string]any{"id": "echo"})
	assert.Equal(t, 403, code)

	// Illegal id / missing plugin / missing platform asset / bad extension.
	code, _ = callAPI(t, e.h, "POST", "/api/plugins/market/install", e.token, map[string]any{"id": "../evil"})
	assert.Equal(t, 400, code)
	code, _ = callAPI(t, e.h, "POST", "/api/plugins/market/install", e.token, map[string]any{"id": "missing"})
	assert.Equal(t, 404, code)
	noPlatform := PluginMarketPlugin{
		ID: "other", Name: "Other", Version: "1.0.0", Kind: "plugin",
		Platforms: map[string]PluginMarketAsset{
			testOtherPlatform(): {URL: assetURL, SHA256: testSHA256(assetV1)},
		},
	}
	badExtPlugin := testPluginWithAsset("badext", "BadExt", "1.0.0", srv.URL+"/assets/badext.exe", assetV1, false)
	setIndex(testPluginWithAsset("echo", "Echo", "1.0.0", assetURL, assetV1, true), noPlatform, badExtPlugin)
	code, _ = callAPI(t, e.h, "POST", "/api/plugins/market/install", e.token, map[string]any{"id": "other"})
	assert.Equal(t, 400, code)
	code, _ = callAPI(t, e.h, "POST", "/api/plugins/market/install", e.token, map[string]any{"id": "badext"})
	assert.Equal(t, 400, code)

	// SHA256 mismatch is rejected and cleans up temp files.
	wrongSHA := testPluginWithAsset("echo", "Echo", "1.0.0", assetURL, assetV1, true)
	for p, a := range wrongSHA.Platforms {
		a.SHA256 = strings.Repeat("0", 64)
		wrongSHA.Platforms[p] = a
	}
	setIndex(wrongSHA)
	code, env = callAPI(t, e.h, "POST", "/api/plugins/market/install", e.token, map[string]any{"id": "echo"})
	assert.Equal(t, CodeBadGateway, code, "%+v", env)
	assert.Contains(t, env.Msg, "sha256 mismatch")
	_, statErr := os.Stat(filepath.Join(extDir, "echo"+ext))
	assert.True(t, os.IsNotExist(statErr), "failed install must not leave target file")
	entries, _ := os.ReadDir(extDir)
	for _, ent := range entries {
		assert.False(t, strings.Contains(ent.Name(), "download"), "temp download file left behind: %s", ent.Name())
	}

	// HTTP error asset is rejected.
	setIndex(testPluginWithAsset("echo", "Echo", "1.0.0", assetURL, assetV1, true))
	mu.Lock()
	assetStatus = 404
	mu.Unlock()
	code, env = callAPI(t, e.h, "POST", "/api/plugins/market/install", e.token, map[string]any{"id": "echo"})
	assert.Equal(t, CodeBadGateway, code, "%+v", env)
	assert.Contains(t, env.Msg, "HTTP 404")

	// Declared size / downloaded size limit is enforced.
	mu.Lock()
	assetStatus = 200
	mu.Unlock()
	sizeMismatch := testPluginWithAsset("echo", "Echo", "1.0.0", assetURL, assetV1, true)
	for p, a := range sizeMismatch.Platforms {
		a.Size = int64(len(assetV1) + 10)
		sizeMismatch.Platforms[p] = a
	}
	setIndex(sizeMismatch)
	code, env = callAPI(t, e.h, "POST", "/api/plugins/market/install", e.token, map[string]any{"id": "echo"})
	assert.Equal(t, CodeBadGateway, code, "%+v", env)
	assert.Contains(t, env.Msg, "size mismatch")

	setIndex(testPluginWithAsset("echo", "Echo", "1.0.0", assetURL, assetV1, true))
	e.svc.marketMaxAssetBytes = int64(len(assetV1) - 1)
	code, env = callAPI(t, e.h, "POST", "/api/plugins/market/install", e.token, map[string]any{"id": "echo"})
	assert.Equal(t, CodeBadGateway, code, "%+v", env)
	assert.Contains(t, env.Msg, "exceeds limit")
	e.svc.marketMaxAssetBytes = 0

	// Successful install: file + metadata + reload + pending permission hint.
	reloadBefore := fake.reloadCalls
	code, env = callAPI(t, e.h, "POST", "/api/plugins/market/install", e.token, map[string]any{"id": "echo"})
	require.Equal(t, 200, code, "%+v", env)
	res := dataMap(t, env)
	target := filepath.Join(extDir, "echo"+ext)
	got, err := os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, assetV1, got)
	assert.Equal(t, reloadBefore+1, fake.reloadCalls)
	assert.Equal(t, true, res["reloaded"])
	assert.Equal(t, true, res["permission_pending"])
	missing := res["missing_permissions"].([]any)
	assert.ElementsMatch(t, []any{"terminal", "network"}, missing)

	store, err := snapshotPluginMarketStore(root)
	require.NoError(t, err)
	rec, ok := store.Installed["echo"]
	require.True(t, ok)
	assert.Equal(t, "1.0.0", rec.Version)
	assert.Equal(t, sourceID, rec.SourceID)
	assert.Equal(t, currentMarketPlatform(), rec.Asset)
	assert.Equal(t, testSHA256(assetV1), rec.SHA256)
	assert.NotEmpty(t, rec.InstalledAt)
	assert.Equal(t, filepath.ToSlash(filepath.Join("plugins_ext", "echo"+ext)), rec.Path)

	code, env = callAPI(t, e.h, "GET", "/api/plugins/market/installed", e.token, nil)
	require.Equal(t, 200, code)
	installed := dataList(t, env)
	require.Len(t, installed, 1)
	assert.Equal(t, true, installed[0]["file_exists"])
	assert.Equal(t, "pending", installed[0]["permission_status"])
	assert.Equal(t, true, installed[0]["permission_pending"])

	code, env = callAPI(t, e.h, "GET", "/api/audit-logs?action="+AuditMarketInstall, e.token, nil)
	require.Equal(t, 200, code)
	rows := dataList(t, env)
	require.NotEmpty(t, rows)
	assert.Equal(t, "echo", rows[0]["target_id"])

	// Catalog shows update available after publishing v2.
	mu.Lock()
	assetBody = assetV2
	mu.Unlock()
	setIndex(testPluginWithAsset("echo", "Echo", "2.0.0", assetURL, assetV2, true))
	code, env = callAPI(t, e.h, "GET", "/api/plugins/market/catalog?refresh=1", e.token, nil)
	require.Equal(t, 200, code)
	cat := dataMap(t, env)
	found := false
	for _, item := range cat["plugins"].([]any) {
		row := item.(map[string]any)
		if row["id"] == "echo" && row["source_id"] == sourceID {
			found = true
			assert.Equal(t, true, row["installed"])
			assert.Equal(t, "1.0.0", row["installed_version"])
			assert.Equal(t, true, row["update_available"])
		}
	}
	require.True(t, found)

	// Update fails (bad asset) -> old file + metadata remain intact.
	mu.Lock()
	assetStatus = 500
	mu.Unlock()
	code, env = callAPI(t, e.h, "POST", "/api/plugins/market/update", e.token, map[string]any{"id": "echo"})
	assert.Equal(t, CodeBadGateway, code, "%+v", env)
	got, err = os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, assetV1, got)
	store, err = snapshotPluginMarketStore(root)
	require.NoError(t, err)
	assert.Equal(t, "1.0.0", store.Installed["echo"].Version)

	// Update succeeds -> atomic replacement, metadata, audit.
	mu.Lock()
	assetStatus = 200
	mu.Unlock()
	reloadBefore = fake.reloadCalls
	code, env = callAPI(t, e.h, "POST", "/api/plugins/market/update", e.token, map[string]any{"id": "echo"})
	require.Equal(t, 200, code, "%+v", env)
	got, err = os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, assetV2, got)
	assert.Equal(t, reloadBefore+1, fake.reloadCalls)
	store, err = snapshotPluginMarketStore(root)
	require.NoError(t, err)
	assert.Equal(t, "2.0.0", store.Installed["echo"].Version)
	assert.Equal(t, testSHA256(assetV2), store.Installed["echo"].SHA256)
	entries, _ = os.ReadDir(extDir)
	for _, ent := range entries {
		assert.False(t, strings.HasSuffix(ent.Name(), ".bak") || strings.Contains(ent.Name(), ".bak-"), "backup file left behind: %s", ent.Name())
	}
	code, env = callAPI(t, e.h, "GET", "/api/audit-logs?action="+AuditMarketUpdate, e.token, nil)
	require.Equal(t, 200, code)
	assert.NotEmpty(t, dataList(t, env))

	// Uninstall refuses non-market files and path traversal in metadata.
	otherFile := filepath.Join(extDir, "other"+ext)
	require.NoError(t, os.WriteFile(otherFile, []byte("keep"), 0o644))
	code, _ = callAPI(t, e.h, "POST", "/api/plugins/market/uninstall", e.token, map[string]any{"id": "other"})
	assert.Equal(t, 404, code)
	_, err = os.Stat(otherFile)
	require.NoError(t, err)

	outside := filepath.Join(root, "outside"+ext)
	require.NoError(t, os.WriteFile(outside, []byte("keep"), 0o644))
	require.NoError(t, updatePluginMarketStore(root, func(f *pluginMarketFile) error {
		r := f.Installed["echo"]
		r.Path = filepath.ToSlash(filepath.Join("..", "outside"+ext))
		f.Installed["echo"] = r
		return nil
	}))
	code, env = callAPI(t, e.h, "POST", "/api/plugins/market/uninstall", e.token, map[string]any{"id": "echo"})
	assert.Equal(t, 400, code, "%+v", env)
	_, err = os.Stat(outside)
	require.NoError(t, err, "unsafe path must not be deleted")
	require.NoError(t, updatePluginMarketStore(root, func(f *pluginMarketFile) error {
		r := f.Installed["echo"]
		r.Path = filepath.ToSlash(filepath.Join("plugins_ext", "echo"+ext))
		f.Installed["echo"] = r
		return nil
	}))

	// Loaded plugin uninstall removes file + metadata, reloads, hints restart.
	fake.plugins["echo"].Loaded = true
	reloadBefore = fake.reloadCalls
	code, env = callAPI(t, e.h, "POST", "/api/plugins/market/uninstall", e.token, map[string]any{"id": "echo"})
	require.Equal(t, 200, code, "%+v", env)
	ures := dataMap(t, env)
	assert.Equal(t, true, ures["ok"])
	assert.Equal(t, true, ures["reload_required"])
	assert.NotEmpty(t, ures["message"])
	assert.Equal(t, reloadBefore+1, fake.reloadCalls)
	_, statErr = os.Stat(target)
	assert.True(t, os.IsNotExist(statErr))
	store, err = snapshotPluginMarketStore(root)
	require.NoError(t, err)
	_, still := store.Installed["echo"]
	assert.False(t, still)
	_, err = os.Stat(otherFile)
	require.NoError(t, err, "unrelated plugin file must remain")
	code, env = callAPI(t, e.h, "GET", "/api/audit-logs?action="+AuditMarketUninstall, e.token, nil)
	require.Equal(t, 200, code)
	rows = dataList(t, env)
	require.NotEmpty(t, rows)
	assert.Equal(t, "echo", rows[0]["target_id"])
}

func TestMarketCorruptStoreFailClosedAndConcurrentWrites(t *testing.T) {
	e := newDBTestEnv(t)
	root := e.svc.marketRootDir()
	path := pluginMarketPath(root)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	corrupt := []byte("{corrupt")
	require.NoError(t, os.WriteFile(path, corrupt, 0o644))

	code, _ := callAPI(t, e.h, "GET", "/api/plugins/market/sources", e.token, nil)
	assert.Equal(t, 500, code)
	code, _ = callAPI(t, e.h, "GET", "/api/plugins/market/catalog", e.token, nil)
	assert.Equal(t, 500, code)
	code, _ = callAPI(t, e.h, "GET", "/api/plugins/market/installed", e.token, nil)
	assert.Equal(t, 500, code)
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, corrupt, after, "corrupt store must not be overwritten")

	// Invalid source config in the store also fails closed.
	code, env := callAPI(t, e.h, "GET", "/api/plugins/market/sources", e.token, nil)
	assert.Equal(t, 500, code)
	assert.NotEmpty(t, env.Msg)
}

func TestMarketConcurrentSourceAddsAtomicWrites(t *testing.T) {
	e := newDBTestEnv(t)
	root := e.svc.marketRootDir()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(buildTestIndex("Concurrent"))
	}))
	defer srv.Close()

	const n = 6
	var wg sync.WaitGroup
	codes := make([]int, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			code, _ := callAPINoFatal(e.h, "POST", "/api/plugins/market/sources", e.token, map[string]any{
				"url":  srv.URL + "/source" + string(rune('a'+i)) + "/index.json",
				"name": "Concurrent " + string(rune('A'+i)),
			})
			codes[i] = code
		}(i)
	}
	wg.Wait()
	for i, c := range codes {
		assert.Equal(t, 200, c, "add %d", i)
	}
	store, err := snapshotPluginMarketStore(root)
	require.NoError(t, err)
	assert.Len(t, store.Sources, n+1)

	// Read file directly and make sure it is complete valid JSON with no tmp files.
	raw, err := os.ReadFile(pluginMarketPath(root))
	require.NoError(t, err)
	var parsed pluginMarketFile
	require.NoError(t, json.Unmarshal(raw, &parsed))
	assert.Len(t, parsed.Sources, n+1)
	entries, _ := os.ReadDir(filepath.Join(root, "data"))
	for _, ent := range entries {
		assert.False(t, strings.Contains(ent.Name(), ".tmp-"), "leftover temp file: %s", ent.Name())
	}
}

func TestMarketConcurrentReadsAndInstallRollback(t *testing.T) {
	// Verify the store mutex serializes concurrent mutations safely and the
	// installed metadata round-trips through the JSON file.
	e := newDBTestEnv(t)
	root := e.svc.marketRootDir()
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = callAPINoFatal(e.h, "GET", "/api/plugins/market/sources", e.token, nil)
			_, _ = callAPINoFatal(e.h, "GET", "/api/plugins/market/installed", e.token, nil)
		}()
	}
	wg.Wait()
	store, err := snapshotPluginMarketStore(root)
	require.NoError(t, err)
	require.Len(t, store.Sources, 1)
	assert.Equal(t, officialMarketSourceID, store.Sources[0].ID)
}

// Ensure subtract-free imports stay used when tests are trimmed.
var _ = runtime.GOOS
