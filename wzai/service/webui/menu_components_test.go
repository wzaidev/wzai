package webui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// viewsRoot is where the vben app keeps page components. The Go service emits
// component paths into the menu, and accessMode=backend turns those paths into
// the ONLY route source, so a typo silently renders the 404 fallback instead of
// failing the build. This test closes that gap.
const viewsRoot = "../../../vue-vben-admin/apps/web-antd/src/views"

// TestMenuComponentsExistOnDisk verifies every component the menu advertises
// resolves to a real .vue file.
func TestMenuComponentsExistOnDisk(t *testing.T) {
	if _, err := os.Stat(viewsRoot); err != nil {
		t.Skipf("vben sources not present at %s: %v", viewsRoot, err)
	}

	check := func(node string, comp string) {
		t.Helper()
		if comp == "" {
			return
		}
		rel := strings.TrimPrefix(comp, "/")
		path := filepath.Join(viewsRoot, filepath.FromSlash(rel)+".vue")
		if _, err := os.Stat(path); err != nil {
			t.Errorf("%s: component %q has no file (%s)", node, comp, path)
		}
	}

	for _, n := range buildMenuTree(map[string]bool{"*": true}, nil) {
		check(n.Path, n.Component)
		for _, c := range n.Children {
			check(n.Path+"/"+c.Path, c.Component)
		}
	}
}

// TestMenuComponentPathsUseRealFilenames pins the two paths that previously
// mismatched (config-center / framework-config), since the folder name and the
// file name differ.
func TestMenuComponentPathsUseRealFilenames(t *testing.T) {
	for _, p := range sysPages {
		switch p.Path {
		case "config":
			if p.Component != "/system/config-center" {
				t.Errorf("config page component = %q, want /system/config-center", p.Component)
			}
		case "framework":
			if p.Component != "/system/framework-config" {
				t.Errorf("framework page component = %q, want /system/framework-config", p.Component)
			}
		}
	}
}

// TestEverySysPageHasComponent guards against forgetting the component when a
// new page is added to the table.
func TestEverySysPageHasComponent(t *testing.T) {
	for _, p := range sysPages {
		if p.Component == "" {
			t.Errorf("page %q has no Component; backend mode would 404", p.Path)
		}
		if !strings.HasPrefix(p.Component, "/") {
			t.Errorf("page %q component %q must be absolute (vben normalizes against src/views)", p.Path, p.Component)
		}
		if p.Group == "" {
			t.Errorf("page %q has no Group; it would be invisible in the sidebar", p.Path)
		}
	}
}

// TestEverySysPageGroupIsKnown ensures no page points at a group that
// menuGroups does not render (a silent "page exists but never shows" bug).
func TestEverySysPageGroupIsKnown(t *testing.T) {
	known := map[string]bool{}
	for _, g := range menuGroups {
		known[g.Key] = true
	}
	for _, p := range sysPages {
		if !known[p.Group] {
			t.Errorf("page %q uses unknown group %q", p.Path, p.Group)
		}
	}
}

// TestMenuIncludesLayoutLinkedRoutes covers routes the layout hard-codes by
// name (user dropdown → Profile, footer → About) plus the default home. In
// backend mode they are not registered anywhere else.
func TestMenuIncludesLayoutLinkedRoutes(t *testing.T) {
	required := map[string]bool{
		"/dashboard": false,
		"/profile":   false,
		"/about":     false,
	}
	for _, n := range buildMenuTree(map[string]bool{"*": true}, nil) {
		if _, ok := required[n.Path]; ok {
			required[n.Path] = true
		}
	}
	for path, seen := range required {
		if !seen {
			t.Errorf("menu missing %q (layout links to it by name)", path)
		}
	}
}
