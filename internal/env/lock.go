package env

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/wellavelino/province/internal/config"
	"github.com/wellavelino/province/internal/errs"
)

// locksDir is the directory in state_dir that holds one lock file per env
// name, <name>.lock. Every command that changes an env (create, destroy,
// gc, protect, expose, unexpose, provision) holds a flock on it, so
// two of them never act on one env at once. The kernel drops a lock when its
// process exits, so a crash leaves no stale lock. Lock files are never
// removed: they sit outside the env's state dir, so destroy can remove that
// dir while a waiter has the file open, and a later env of the same name
// locks the same file. The name starts with a dot, which no env name can,
// and holds no province.json, so listings skip it.
const locksDir = ".locks"

// errBusy is wrapped by the refusal for an env another command holds.
var errBusy = errors.New("env is busy")

// notFound is the error for an env with no state dir or record: a
// refusal, as nothing was attempted.
func (m *Manager) notFound(name string) error {
	return errs.Refusedf("env %s not found in %s", name, m.Cfg.StateDir)
}

// lock takes env name's lock without waiting; a held lock is a Refused
// error wrapping errBusy. Without create, an env with no state dir is not
// found and no lock file is made for it. Callers read the env's record
// only after taking the lock.
func (m *Manager) lock(name string, create bool) (unlock func(), err error) {
	if err := config.ValidName(name); err != nil {
		return nil, &errs.Error{Kind: errs.Refused, Err: err}
	}
	if !create {
		if _, err := os.Stat(m.dir(name)); errors.Is(err, fs.ErrNotExist) {
			return nil, m.notFound(name)
		}
	}
	return m.lockFile("env "+name, name+".lock")
}

// lockFile takes the lock file in locksDir that guards what, such as "env
// api".
func (m *Manager) lockFile(what, file string) (unlock func(), err error) {
	dir := filepath.Join(m.Cfg.StateDir, locksDir)
	if err := mkdirAll(dir); err != nil {
		return nil, errs.Preflightf("lock %s: %v", what, err)
	}
	path := filepath.Join(dir, file)
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, errs.Preflightf("lock %s: %v", what, err)
	}
	held, err := tryLock(f)
	if err != nil {
		f.Close()
		return nil, errs.Preflightf("lock %s: flock %s: %v", what, path, err)
	}
	if !held {
		f.Close()
		return nil, errs.Refusedf("%s is busy: another province command is changing it (it holds %s); wait for it to finish and retry: %w", what, path, errBusy)
	}
	return func() { f.Close() }, nil
}
