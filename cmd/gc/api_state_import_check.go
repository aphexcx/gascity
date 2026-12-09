package main

import (
	"path/filepath"

	"github.com/gastownhall/gascity/internal/api"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/fsys"
)

// LoadCityForCheck composes the city at cityPath from fs the way this
// controller's reload composes it, extra config files included, so a pack add
// over the API checks the configuration the running city would adopt.
func (cs *controllerState) LoadCityForCheck(fs fsys.FS, cityPath string) (*config.City, []string, error) {
	cfg, prov, err := composeCityConfigForReload(fs, filepath.Join(cityPath, "city.toml"), cityPath, extraConfigFiles)
	if err != nil {
		return nil, nil, err
	}
	return cfg, prov.Warnings, nil
}

// ValidatePackRuntimes vets pack-declared runtimes against this binary's
// builtin runtime names, as the reload does.
func (cs *controllerState) ValidatePackRuntimes(cfg *config.City) error {
	return validatePackRuntimeRegistrations(cfg)
}

var _ api.CityLoadChecker = (*controllerState)(nil)
