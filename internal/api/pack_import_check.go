package api

import (
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/importsvc"
)

// CityLoadChecker is implemented by a State that composes a candidate city
// configuration the way the running city's reload composes it. The pack add
// handler hands it to importsvc, so an add over the API refuses what the
// city's own reload would refuse. A State without it gets importsvc's plain
// loader and no pack-runtime check.
type CityLoadChecker interface {
	// LoadCityForCheck composes the city at cityPath from fs as a reload
	// would and returns its load warnings.
	LoadCityForCheck(fs fsys.FS, cityPath string) (*config.City, []string, error)
	// ValidatePackRuntimes vets pack-declared runtimes against the builtin
	// runtimes of the binary serving the city.
	ValidatePackRuntimes(cfg *config.City) error
}

// packImportSeams holds the network- and git-touching importsvc seams of the
// pack handlers. The zero value calls packman directly; tests set fields to
// keep the network out while the rest of the add runs for real.
var packImportSeams importsvc.Deps

// packImportDeps is the importsvc dependency set for a pack add or remove on
// this server: the seams and the state's city load check. The default add and
// remove seams add the untrusted-source fence.
func (s *Server) packImportDeps() importsvc.Deps {
	deps := packImportSeams
	if checker, ok := s.state.(CityLoadChecker); ok {
		deps.LoadCity = checker.LoadCityForCheck
		deps.PackRuntimes = checker.ValidatePackRuntimes
	}
	return deps
}
