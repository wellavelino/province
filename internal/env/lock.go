package env

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/wellavelino/province/internal/config"
	"github.com/wellavelino/province/internal/errs"
)

// lockFile is the file in an env's state dir that the commands changing
// the env (create --apply, destroy, gc, protect) hold a flock on, so two
// of them never act on one env at once. The kernel drops the lock when
// the process exits, so a crash leaves no stale lock.
const lockFile = ".province.lock"

// errBusy is wrapped by the refusal for an env another command holds.
var errBusy = errors.New("env is busy")

// notFound is the error for an env with no state dir or record.
func (m *Manager) notFound(name string) error {
	return fmt.Errorf("env %s not found in %s", name, m.Cfg.StateDir)
}

// lock takes env name's lock without waiting; a held lock is a Refused
// error wrapping errBusy. With create the state dir is made when missing
// (create --apply of a new env), and unlock removes the dir again when no
// record was written to it; without create a missing dir is not found.
// The lock is bound to the lock file's path: when destroy removed the
// file under a waiter, the waiter takes the new one, or finds no env.
func (m *Manager) lock(name string, create bool) (unlock func(), err error) {
	if err := config.ValidName(name); err != nil {
		return nil, &errs.Error{Kind: errs.Refused, Err: err}
	}
	dir := m.dir(name)
	path := filepath.Join(dir, lockFile)
	for range 3 {
		if create {
			if err := mkdirAll(dir); err != nil {
				return nil, err
			}
		} else if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
			return nil, m.notFound(name)
		}
		f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
		if errors.Is(err, fs.ErrNotExist) && !create {
			return nil, m.notFound(name) // destroyed meanwhile
		}
		if err != nil {
			return nil, fmt.Errorf("lock env %s: %w", name, err)
		}
		held, err := tryLock(f)
		if err != nil {
			f.Close()
			return nil, fmt.Errorf("lock env %s: %w", name, err)
		}
		if !held {
			f.Close()
			return nil, errs.Refusedf("env %s is busy: another province command is changing it (it holds %s); wait for it to finish and retry: %w", name, path, errBusy)
		}
		if same(f, path) {
			return func() {
				if create {
					if _, err := os.Stat(filepath.Join(dir, MetadataFile)); errors.Is(err, fs.ErrNotExist) {
						_ = os.Remove(path)
						_ = os.Remove(dir) // only if empty
					}
				}
				f.Close()
			}, nil
		}
		f.Close() // the file was removed or replaced after we opened it
	}
	return nil, fmt.Errorf("lock env %s: %s keeps changing; retry", name, path)
}

// same reports whether f is still the file at path.
func same(f *os.File, path string) bool {
	a, err := f.Stat()
	if err != nil {
		return false
	}
	b, err := os.Stat(path)
	return err == nil && os.SameFile(a, b)
}

// removeState removes env state dir dir, its lock file last, so a command
// waiting on the lock finds the env gone rather than a half-removed dir.
func removeState(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.Name() == lockFile {
			continue
		}
		if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
			return err
		}
	}
	if err := os.Remove(filepath.Join(dir, lockFile)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := os.Remove(dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
