package webui

import (
	"runtime"
	"testing"
)

func TestMarketPlatformMuslDetection(t *testing.T) {
	old := marketMuslDetector
	t.Cleanup(func() { marketMuslDetector = old })

	marketMuslDetector = func() bool { return false }
	if got, want := currentMarketPlatform(), runtime.GOOS+"-"+runtime.GOARCH; got != want {
		t.Fatalf("non-musl platform = %q, want %q", got, want)
	}
	marketMuslDetector = func() bool { return true }
	got := currentMarketPlatform()
	if runtime.GOOS == "linux" {
		if want := "linux-musl-" + runtime.GOARCH; got != want {
			t.Fatalf("musl platform = %q, want %q", got, want)
		}
		if !isSupportedMarketPlatform(got) {
			t.Fatalf("musl platform %q should be supported", got)
		}
	} else if want := runtime.GOOS + "-" + runtime.GOARCH; got != want {
		t.Fatalf("non-linux platform = %q, want %q", got, want)
	}
}

func TestValidateMarketIndexKindBundle(t *testing.T) {
	idx := &PluginMarketIndex{Schema: 1, Plugins: []PluginMarketPlugin{{
		ID: "official-extras", Name: "Bundle", Version: "1.1.0", Kind: "bundle",
		Platforms: map[string]PluginMarketAsset{
			"windows-amd64": {URL: "https://example.com/bundle.dll", SHA256: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"},
		},
	}}}
	if err := validateMarketIndex(idx); err != nil {
		t.Fatalf("bundle kind should be accepted: %v", err)
	}
	idx.Plugins[0].Kind = "not-a-kind"
	if err := validateMarketIndex(idx); err == nil {
		t.Fatal("unknown kind should be rejected")
	}
}
