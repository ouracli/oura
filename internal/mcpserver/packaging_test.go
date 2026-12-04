package mcpserver

import (
	"encoding/json"
	"maps"
	"os"
	"regexp"
	"slices"
	"testing"
)

const (
	bundleManifestPath = "../../mcpb/manifest.json"
	registryEntryPath  = "../../server.json"
	registryServerName = "io.github.ouracli/oura"
)

func readJSONFile(t *testing.T, path string, into any) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if err := json.Unmarshal(raw, into); err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
}

type bundleLaunch struct {
	Command string   `json:"command"`
	Args    []string `json:"args"`
}

type bundleManifest struct {
	Name           string `json:"name"`
	Version        string `json:"version"`
	ToolsGenerated bool   `json:"tools_generated"`
	Tools          []struct {
		Name        string `json:"name"`
		Description string `json:"description"`
	} `json:"tools"`
	Server struct {
		Type      string `json:"type"`
		MCPConfig struct {
			bundleLaunch
			PlatformOverrides map[string]bundleLaunch `json:"platform_overrides"`
		} `json:"mcp_config"`
	} `json:"server"`
	Compatibility struct {
		Platforms []string `json:"platforms"`
	} `json:"compatibility"`
}

func TestBundleManifestListsExactlyTheToolsOfADefaultSession(t *testing.T) {
	var manifest bundleManifest
	readJSONFile(t, bundleManifestPath, &manifest)

	var listed []string
	for _, tool := range manifest.Tools {
		if tool.Description == "" {
			t.Errorf("tool %s has no description in the bundle manifest", tool.Name)
		}
		listed = append(listed, tool.Name)
	}
	slices.Sort(listed)

	served := slices.Sorted(maps.Keys(listTools(t, session(t, BuildInfo{Version: "1.2.3"}, false))))

	if !slices.Equal(listed, served) {
		t.Errorf("bundle manifest tools differ from a default session\nmanifest: %v\nserved:   %v", listed, served)
	}
	if manifest.ToolsGenerated {
		t.Error("tools_generated is true although the manifest lists every tool")
	}
}

func TestBundleStartsTheServerOnEveryPlatformItClaims(t *testing.T) {
	var manifest bundleManifest
	readJSONFile(t, bundleManifestPath, &manifest)

	if manifest.Server.Type != "binary" {
		t.Errorf("server.type = %q, want binary", manifest.Server.Type)
	}
	if want := []string{"mcp", "serve"}; !slices.Equal(manifest.Server.MCPConfig.Args, want) {
		t.Errorf("args = %v, want %v", manifest.Server.MCPConfig.Args, want)
	}

	commands := map[string]string{"darwin": manifest.Server.MCPConfig.Command}
	for platform, override := range manifest.Server.MCPConfig.PlatformOverrides {
		commands[platform] = override.Command
		if len(override.Args) != 0 {
			t.Errorf("%s overrides the arguments with %v", platform, override.Args)
		}
	}
	want := map[string]string{
		"darwin": "${__dirname}/server/oura",
		"linux":  "${__dirname}/server/oura-linux",
		"win32":  "${__dirname}/server/oura.exe",
	}
	if !maps.Equal(commands, want) {
		t.Errorf("commands = %v, want %v", commands, want)
	}

	platforms := slices.Sorted(slices.Values(manifest.Compatibility.Platforms))
	if !slices.Equal(platforms, slices.Sorted(maps.Keys(want))) {
		t.Errorf("compatibility.platforms = %v, want one per command", platforms)
	}
}

type registryEntry struct {
	Schema      string `json:"$schema"`
	Name        string `json:"name"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Version     string `json:"version"`
	Repository  struct {
		URL    string `json:"url"`
		Source string `json:"source"`
	} `json:"repository"`
	Packages []struct {
		RegistryType string `json:"registryType"`
		Identifier   string `json:"identifier"`
		Version      string `json:"version"`
		FileSHA256   string `json:"fileSha256"`
		Transport    struct {
			Type string `json:"type"`
		} `json:"transport"`
	} `json:"packages"`
}

func TestRegistryEntryIsOneStdioBundleFromThisRepositorysReleases(t *testing.T) {
	var entry registryEntry
	readJSONFile(t, registryEntryPath, &entry)

	if entry.Name != registryServerName {
		t.Errorf("name = %q, want %q", entry.Name, registryServerName)
	}
	if entry.Repository.URL != "https://github.com/ouracli/oura" || entry.Repository.Source != "github" {
		t.Errorf("repository = %+v", entry.Repository)
	}
	if len(entry.Packages) != 1 {
		t.Fatalf("packages = %d, want 1", len(entry.Packages))
	}
	pkg := entry.Packages[0]
	if pkg.RegistryType != "mcpb" || pkg.Transport.Type != "stdio" {
		t.Errorf("package is %s over %s, want mcpb over stdio", pkg.RegistryType, pkg.Transport.Type)
	}
	wantURL := "https://github.com/ouracli/oura/releases/download/v" + entry.Version + "/oura_" + entry.Version + ".mcpb"
	if pkg.Identifier != wantURL {
		t.Errorf("identifier = %q, want %q", pkg.Identifier, wantURL)
	}
	if pkg.Version != entry.Version {
		t.Errorf("package version %q differs from server version %q", pkg.Version, entry.Version)
	}
	if !regexp.MustCompile(`^[a-f0-9]{64}$`).MatchString(pkg.FileSHA256) {
		t.Errorf("fileSha256 = %q, want 64 lowercase hex digits", pkg.FileSHA256)
	}
}

func TestRegistryEntryStaysWithinTheRegistrysLengthLimits(t *testing.T) {
	var entry registryEntry
	readJSONFile(t, registryEntryPath, &entry)

	if n := len(entry.Description); n == 0 || n > 100 {
		t.Errorf("description is %d characters, the registry allows 1 to 100", n)
	}
	if n := len(entry.Title); n == 0 || n > 100 {
		t.Errorf("title is %d characters, the registry allows 1 to 100", n)
	}
}

func TestBundleAndRegistryEntryCarryThePlaceholderVersionTheReleaseReplaces(t *testing.T) {
	var manifest bundleManifest
	readJSONFile(t, bundleManifestPath, &manifest)
	var entry registryEntry
	readJSONFile(t, registryEntryPath, &entry)

	if manifest.Version != "0.0.0" || entry.Version != "0.0.0" {
		t.Errorf("committed versions are %q (bundle) and %q (registry entry), want the placeholder 0.0.0", manifest.Version, entry.Version)
	}
}
