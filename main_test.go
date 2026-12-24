package main

import (
	"testing"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/manifest"
)

func TestManifestLoadsAndValidates(t *testing.T) {
	parsed, err := manifest.Load(manifestJSON)
	if err != nil {
		t.Fatalf("load manifest: %v", err)
	}
	if err := manifest.Validate(parsed); err != nil {
		t.Fatalf("validate manifest: %v", err)
	}
	if parsed.GetPluginId() != "watchlo.watchprovider" {
		t.Fatalf("plugin_id = %q", parsed.GetPluginId())
	}
	capabilities := parsed.GetCapabilities()
	if len(capabilities) != 1 || capabilities[0].GetId() != "watchlo" {
		t.Fatalf("capabilities = %v", capabilities)
	}
	descriptor := capabilities[0].GetWatchSyncProvider()
	if methods := descriptor.GetAuthMethods(); len(methods) != 1 || methods[0] != pluginv1.WatchSyncAuthMethod_WATCH_SYNC_AUTH_METHOD_API_KEY {
		t.Fatalf("auth methods = %v, want API key only", methods)
	}
	if descriptor.GetMaxBatchSize() != 200 {
		t.Fatalf("max batch size = %d", descriptor.GetMaxBatchSize())
	}
}

// The curated catalog requires the complete presentation block and a
// source_url equal to the repository the release comes from.
func TestManifestCatalogPresentation(t *testing.T) {
	parsed, err := manifest.Load(manifestJSON)
	if err != nil {
		t.Fatalf("load manifest: %v", err)
	}
	if err := manifest.ValidateCatalogPresentation(parsed, "https://github.com/sahara101/silo-plugin-watchprovider-watchlo"); err != nil {
		t.Fatalf("catalog presentation: %v", err)
	}
}
