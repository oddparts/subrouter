package claude

import "oddparts.dev/subrouter/internal/fsutil"

func renameProfileInstanceNoReplace(source, destination string) error {
	return fsutil.RenameNoReplace(source, destination)
}
