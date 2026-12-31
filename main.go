// Command silo-plugins-requests-arr handles Silo requests with Sonarr, Radarr
// and Shelfarr (request_system.v1). It can also fulfill Silo's built-in movie
// and series requests (request_router.v1), and it has a page of its own to
// request audiobooks (http_routes.v1).
package main

import (
	_ "embed"

	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/runtime"

	"github.com/Silo-Community/silo-plugins-requests-arr/internal/requests"
	"github.com/Silo-Community/silo-plugins-requests-arr/internal/router"
)

var version string

//go:embed manifest.json
var manifestJSON []byte

func main() {
	system := requests.New(func() requests.Host {
		if host := runtime.Host(); host != nil {
			return host.RequestSystem()
		}
		return nil
	})
	runtime.ServeManifestWithOptions(manifestJSON, version,
		runtime.CapabilityServers{RequestRouter: router.New(), HttpRoutes: requests.NewBooksPage(system)},
		runtime.WithRequestSystem(system), runtime.WithRequestRules(system), runtime.WithConfigure(system.Configure), runtime.WithConfigurationChecks(requests.Checks{}))
}
