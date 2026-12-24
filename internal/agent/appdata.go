package agent

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

// SettingExistingData is the deploy setting that says what to do when the app's data folder already has content
// from an earlier deploy. It is not an app setting: the manager takes it out before the app sees its settings.
//
//	(absent)    refuse, because a new deploy usually brings a new password and the old data keeps the old one
//	"reuse"     use the data as it is; the caller must supply the password the data was made with
//	"move_aside" rename the old folder out of the way and start empty; nothing is ever deleted
const SettingExistingData = "existing_data"

const (
	dataReuse     = "reuse"
	dataMoveAside = "move_aside"

	// existingDataMarker starts the refusal message, so the controller can tell this refusal from any other conflict.
	existingDataMarker = "existing data:"
)

// existingDataError is the refusal to deploy over data that is already there. It is a precondition failure (the
// request is fine, the node's state is not what it needs), not a bad request and not an unreachable node.
type existingDataError struct{ app, dir string }

func (e existingDataError) Error() string {
	return fmt.Sprintf("%s %s already has data on this node (%s) from an earlier deploy. Reuse it with the password it was made with, or move it aside and start fresh",
		existingDataMarker, e.app, e.dir)
}

// splitExistingData takes the data choice out of the settings and returns the rest for the app.
func splitExistingData(settings map[string]string) (mode string, rest map[string]string, err error) {
	rest = make(map[string]string, len(settings))
	for k, v := range settings {
		if k != SettingExistingData {
			rest[k] = v
		}
	}
	mode = settings[SettingExistingData]
	switch mode {
	case "", dataReuse, dataMoveAside:
		return mode, rest, nil
	}
	return "", nil, invalidAppError{fmt.Sprintf("%s must be %q or %q", SettingExistingData, dataReuse, dataMoveAside)}
}

// hasContent reports whether dir holds any file or link at any depth. A folder that is not there yet, or only holds
// empty folders (as a first run leaves), is fresh.
func hasContent(dir string) (bool, error) {
	errFound := errors.New("found")
	err := filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			return errFound
		}
		return nil
	})
	switch {
	case errors.Is(err, errFound):
		return true, nil
	case errors.Is(err, fs.ErrNotExist), err == nil:
		return false, nil
	}
	return false, fmt.Errorf("check %s for existing data: %w", dir, err)
}

// moveAside renames dir to a name beside it that says when, and returns that name. It never overwrites or deletes:
// if the name is taken it tries another.
func moveAside(dir string, now time.Time) (string, error) {
	base := dir + ".old-" + now.UTC().Format("20060102T150405Z")
	for i := 0; i < 100; i++ {
		dest := base
		if i > 0 {
			dest = base + "-" + strconv.Itoa(i+1)
		}
		if _, err := os.Lstat(dest); err == nil {
			continue
		} else if !errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("move %s aside: %w", dir, err)
		}
		if err := os.Rename(dir, dest); err != nil {
			return "", fmt.Errorf("move %s aside: %w", dir, err)
		}
		return dest, nil
	}
	return "", fmt.Errorf("move %s aside: no free name", dir)
}
