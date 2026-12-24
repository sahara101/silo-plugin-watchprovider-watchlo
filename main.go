package main

import (
	_ "embed"

	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/runtime"
	"github.com/sahara101/silo-plugin-watchprovider-watchlo/provider"
)

// version is set at build time with -ldflags "-X main.version=...".
var version string

//go:embed manifest.json
var manifestJSON []byte

func main() {
	runtime.ServeManifestWithOptions(manifestJSON, version, runtime.CapabilityServers{
		WatchSyncProvider: provider.NewServer(nil),
	})
}
