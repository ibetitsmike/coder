package forkcompute

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/gofrs/flock"
)

const moduleMaxArchive = 16 << 20

var errModuleMissing = errors.New("module not published")

type moduleRecord struct {
	SHA256    string    `json:"sha256"`
	Registry  string    `json:"registry,omitempty"`
	Origin    string    `json:"origin,omitempty"`
	Size      int64     `json:"size"`
	StoredAt  time.Time `json:"stored_at"`
	Published bool      `json:"published"`
}

type moduleStore struct {
	cfg     modulePolicy
	dir     string
	lock    *flock.Flock
	records map[string]moduleRecord
	used    int64
}

// A shared, private filesystem with advisory locks and atomic rename is
// required. Serialize quota checks, cold misses and publication per profile,
// including across coderd replicas. No credentials are kept in the manifest.
func (m *moduleRegistry) open(ctx context.Context, p Profile, cfg modulePolicy) (*moduleStore, error) {
	policy, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	id := fmt.Sprintf("%x", sha256.Sum256(fmt.Appendf(nil, "%s:%d:%s", p.Name, p.Version, policy)))
	dir := filepath.Join(m.dir, p.OrganizationID.String(), id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	s := &moduleStore{dir: dir, cfg: cfg, lock: flock.New(filepath.Join(dir, "lock")), records: make(map[string]moduleRecord)}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	ok, err := s.lock.TryLockContext(ctx, 25*time.Millisecond)
	if err != nil || !ok {
		return nil, errors.New("registry busy")
	}
	if err := s.load(); err != nil {
		_ = s.lock.Close()
		return nil, err
	}
	return s, nil
}

func (s *moduleStore) load() error {
	data, err := os.ReadFile(filepath.Join(s.dir, "manifest.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, &s.records); err != nil || s.records == nil {
		return errors.New("invalid module manifest")
	}
	var expired []string
	for key, record := range s.records {
		if record.Size > 0 && s.cfg.Retention > 0 && time.Since(record.StoredAt) >= time.Duration(s.cfg.Retention)*24*time.Hour {
			// Keep the original digest even after eviction. A re-fetch may
			// replenish bytes but cannot change an immutable module version.
			record.Size = 0
			s.records[key] = record
			expired = append(expired, key)
		}
		s.used += record.Size
	}
	if len(expired) == 0 {
		return nil
	}
	if err := s.save(); err != nil {
		return err
	}
	for _, key := range expired {
		if err := os.Remove(s.file(key)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func (s *moduleStore) file(key string) string {
	return filepath.Join(s.dir, fmt.Sprintf("%x.zip", sha256.Sum256([]byte(key))))
}

func (s *moduleStore) save() error {
	data, err := json.Marshal(s.records)
	if err != nil {
		return err
	}
	return s.write(filepath.Join(s.dir, "manifest.json"), data)
}

func (s *moduleStore) write(name string, data []byte) error {
	temp := filepath.Join(s.dir, ".staging")
	if err := os.WriteFile(temp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(temp, name)
}

func (s *moduleStore) put(key string, data []byte, record moduleRecord) error {
	record.SHA256 = fmt.Sprintf("%x", sha256.Sum256(data))
	record.Size = int64(len(data))
	record.StoredAt = time.Now().UTC()
	old, exists := s.records[key]
	if exists && record.SHA256 != old.SHA256 {
		return errors.New("module version already pinned")
	}
	if old.Size > 0 {
		return nil
	}
	if record.Size > s.cfg.Quota-s.used || len(s.records) >= 10000 && !exists {
		return errors.New("module quota exceeded")
	}
	if err := validateModuleArchive(data); err != nil {
		return err
	}
	if err := s.write(s.file(key), data); err != nil {
		return err
	}
	s.records[key] = record
	if err := s.save(); err != nil {
		_ = os.Remove(s.file(key))
		return err
	}
	return nil
}

func (s *moduleStore) serve(w http.ResponseWriter, key string) {
	record := s.records[key]
	data, err := os.ReadFile(s.file(key))
	if err != nil || fmt.Sprintf("%x", sha256.Sum256(data)) != record.SHA256 {
		http.Error(w, "module integrity check failed", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("X-Module-SHA256", record.SHA256)
	_, _ = w.Write(data)
}

func (s *moduleStore) manage(w http.ResponseWriter, r *http.Request, op, key string) {
	record, exists := s.records[key]
	if !exists && op != "upload" {
		http.Error(w, "missing module "+key, http.StatusNotFound)
		return
	}
	switch op {
	case "upload":
		data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, moduleMaxArchive))
		if err != nil {
			http.Error(w, "invalid module body", http.StatusBadRequest)
			return
		}
		if err = s.put(key, data, moduleRecord{}); err != nil {
			if errors.Is(err, errModuleNested) {
				http.Error(w, errModuleNested.Error(), http.StatusConflict)
				return
			}
			http.Error(w, "module rejected: invalid archive, quota exceeded, or version pinned", http.StatusConflict)
			return
		}
	case "review":
		s.serve(w, key)
		return
	case "publish":
		var input struct {
			SHA256 string `json:"sha256"`
		}
		data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1024))
		if err != nil || Decode(data, &input) != nil || input.SHA256 != record.SHA256 {
			http.Error(w, "reviewed digest required", http.StatusConflict)
			return
		}
		record.Published = true
		s.records[key] = record
		if err := s.save(); err != nil {
			http.Error(w, "publish failed", http.StatusServiceUnavailable)
			return
		}
	default:
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(s.records[key])
}

func (s *moduleStore) resolve(ctx context.Context, client *http.Client, address, version string) error {
	key := address + "@" + version
	if record := s.records[key]; record.Published && record.Size > 0 {
		return nil
	}
	if s.cfg.Policy != "pull-through" {
		return errModuleMissing
	}
	up, ok := s.cfg.upstream(address)
	if !ok {
		return errModulePolicy
	}
	base := "https://" + up.Registry + "/" + modulePrefix + address + "/"
	_, metadata, err := moduleGet(ctx, client, base+"versions", http.StatusOK, 1<<20)
	if err != nil {
		return err
	}
	var versions struct {
		Modules []struct {
			Versions []struct {
				Version string `json:"version"`
			} `json:"versions"`
		} `json:"modules"`
	}
	if json.Unmarshal(metadata, &versions) != nil || len(versions.Modules) != 1 {
		return errModulePolicy
	}
	found := false
	for _, v := range versions.Modules[0].Versions {
		if v.Version == version {
			found = true
			break
		}
	}
	if !found {
		return errModuleMissing
	}
	header, _, err := moduleGet(ctx, client, base+version+"/download", http.StatusNoContent, 0)
	if err != nil {
		return err
	}
	target, err := url.Parse(header.Get("X-Terraform-Get"))
	if err != nil || target.Scheme != "https" || target.User != nil || target.Fragment != "" ||
		!slices.Contains(up.Origins, "https://"+target.Host) {
		return errModulePolicy
	}
	_, data, err := moduleGet(ctx, client, target.String(), http.StatusOK, min(moduleMaxArchive, s.cfg.Quota-s.used))
	if err != nil {
		return err
	}
	return s.put(key, data, moduleRecord{Published: true, Registry: up.Registry, Origin: "https://" + target.Host})
}

func moduleGet(ctx context.Context, client *http.Client, location string, status int, limit int64) (http.Header, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, location, nil)
	if err != nil {
		return nil, nil, errModulePolicy
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, errModulePolicy
	}
	defer resp.Body.Close()
	if resp.StatusCode != status {
		return nil, nil, errModulePolicy
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, nil, errModulePolicy
	}
	return resp.Header, data, nil
}
