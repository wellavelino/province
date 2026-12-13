package env

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"sync"
)

// Live status values besides the API's own (running, stopped).
const (
	LiveUnknown    = "unknown"     // the host could not be asked
	LiveNotCreated = "not_created" // planned only, no guest yet
	LiveMissing    = "missing"     // the recorded vmid is not on the host
)

// View is an environment's record plus what its host reports now.
type View struct {
	Metadata
	LiveStatus string `json:"live_status"`
	Expired    bool   `json:"expired"`
	Error      string `json:"error,omitempty"`
	SSH        string `json:"ssh,omitempty"`
}

func (m *Manager) view(md *Metadata) View {
	v := View{Metadata: *md, Expired: md.expired(m.Now())}
	v.Kind = md.kind() // a record from before kinds is a container
	if md.Status == StatusBootstrapped {
		v.SSH = m.sshHintFor(md)
	}
	if !md.created() {
		v.LiveStatus = LiveNotCreated
	}
	return v
}

// List returns every environment in state_dir, sorted by name, with one API
// call per distinct host. An unreachable host or a corrupt province.json marks
// that environment unknown instead of failing the list.
func (m *Manager) List(ctx context.Context) ([]View, error) {
	entries, err := m.allMetadataEntries()
	if err != nil {
		return nil, err
	}
	views := []View{}
	byHostBackend := map[string][]int{}
	for _, e := range entries {
		if e.err != nil {
			views = append(views, View{
				Metadata:   Metadata{Name: e.dir},
				LiveStatus: LiveUnknown,
				Error:      e.err.Error(),
			})
			continue
		}
		md := e.md
		views = append(views, m.view(md))
		if md.created() {
			key := md.Host + "\x00" + md.backend()
			byHostBackend[key] = append(byHostBackend[key], len(views)-1)
		}
	}
	var wg sync.WaitGroup
	for _, idx := range byHostBackend {
		wg.Add(1)
		go func(idx []int) {
			defer wg.Done()
			mds := make([]*Metadata, len(idx))
			for k, i := range idx {
				mds[k] = &views[i].Metadata
			}
			// Every env in this group has the same Host and backend, so hostOf
			// checks that the host still exists with that backend.
			h, err := m.hostOf(mds[0])
			var lv []live
			if err == nil {
				lv, err = statuses(ctx, m.backendFor(h), mds)
			}
			for k, i := range idx {
				if err != nil {
					views[i].LiveStatus, views[i].Error = LiveUnknown, err.Error()
					continue
				}
				views[i].LiveStatus = lv[k].Status
				if lv[k].Err != nil {
					views[i].Error = lv[k].Err.Error()
				}
			}
		}(idx)
	}
	wg.Wait()
	sort.Slice(views, func(i, j int) bool { return views[i].Name < views[j].Name })
	return views, nil
}

// recordedVMIDs returns every VMID an env in state_dir records.
func (m *Manager) recordedVMIDs() (map[int]bool, error) {
	entries, err := m.allMetadataEntries()
	if err != nil {
		return nil, err
	}
	ids := map[int]bool{}
	for _, e := range entries {
		if e.err != nil {
			m.logf("warning: skipping corrupt env %s: %v", e.dir, e.err)
			continue
		}
		if e.md.VMID != 0 {
			ids[e.md.VMID] = true
		}
	}
	return ids, nil
}

// metadataEntry is one state directory with a province.json: either its parsed
// record or the error reading it.
type metadataEntry struct {
	dir string
	md  *Metadata
	err error
}

// allMetadataEntries returns every env directory in state_dir that has a
// province.json, sorted by name. A corrupt or unreadable province.json is
// returned as an entry with err set rather than aborting the walk.
func (m *Manager) allMetadataEntries() ([]metadataEntry, error) {
	entries, err := os.ReadDir(m.Cfg.StateDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []metadataEntry
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		md, err := readMetadata(filepath.Join(m.Cfg.StateDir, e.Name()))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			out = append(out, metadataEntry{dir: e.Name(), err: err})
			continue
		}
		out = append(out, metadataEntry{dir: e.Name(), md: md})
	}
	nameOf := func(e metadataEntry) string {
		if e.md != nil && e.md.Name != "" {
			return e.md.Name
		}
		return e.dir
	}
	sort.Slice(out, func(i, j int) bool { return nameOf(out[i]) < nameOf(out[j]) })
	return out, nil
}
