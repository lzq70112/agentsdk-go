package plugin

import (
	"os"
	"path/filepath"
	"testing"
)

// T35 #118: 损坏 registry JSON 不再静默当空表——返回错误让调用方（Discover
// 返回 errs）显式感知；文件不存在仍视为空表。
func TestLoadRegistryCorruptedReturnsError(t *testing.T) {
	root := t.TempDir()
	if _, err := loadRegistry(root); err != nil {
		t.Fatalf("missing file must be empty, got %v", err)
	}
	path, _ := registryPaths(root)
	os.WriteFile(path, []byte("{not-json"), 0o644)
	if entries, err := loadRegistry(root); err == nil {
		t.Fatalf("corrupted JSON must error, got entries=%v", entries)
	}
}

func TestLoadKnownMarketplacesCorruptedReturnsError(t *testing.T) {
	root := t.TempDir()
	_, path := registryPaths(root)
	os.WriteFile(path, []byte("[broken"), 0o644)
	if _, err := loadKnownMarketplaces(root); err == nil {
		t.Fatal("corrupted marketplaces JSON must error")
	}
}

// T35 #118: Discover 把 registry 损坏纳入返回错误（不再静默丢全部插件）。
func TestDiscoverCorruptedRegistrySurfacesError(t *testing.T) {
	root := t.TempDir()
	path, _ := registryPaths(root)
	os.WriteFile(path, []byte("garbage"), 0o644)
	_, errs := Discover(root)
	if len(errs) == 0 {
		t.Fatal("Discover must surface corrupted registry as error")
	}
	_ = filepath.Separator
}
