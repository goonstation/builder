package build

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// RscPolicy controls when a shared package gets a new preload URL.
type RscPolicy struct {
	AutoRotate    bool
	RotateBytes   int
	RotatePercent int
	MinVersion    int
}

type resource struct {
	Size   int64
	SHA256 string
}

type manifest map[string]resource

// BYOND 516 records start with a little-endian length (excluding the
// length and live flag), then the live flag. Live records contain a type,
// checksum, two timestamps, payload size, NUL-terminated path and payload.
// Incremental compiles can leave unused records and trailing padding.
func readManifest(src io.Reader) (manifest, error) {
	r := bufio.NewReaderSize(src, 64<<10)
	m := manifest{}
	buf := make([]byte, 32<<10)
	for {
		var head [5]byte
		if _, err := io.ReadFull(r, head[:]); err == io.EOF {
			break
		} else if err != nil {
			return nil, err
		}
		n := int64(binary.LittleEndian.Uint32(head[:]))
		record := &io.LimitedReader{R: r, N: n}
		switch head[4] {
		case 0: // unused
		case 1:
			var meta [17]byte
			if _, err := io.ReadFull(record, meta[:]); err != nil {
				return nil, fmt.Errorf("short resource header: %w", err)
			}
			size := int64(binary.LittleEndian.Uint32(meta[13:]))
			// ReadSlice bounds the path allocation even for malformed input.
			raw, err := r.ReadSlice(0)
			record.N -= int64(len(raw))
			if err != nil || len(raw) < 2 || !utf8.Valid(raw) || size > record.N {
				return nil, errors.New("invalid resource path or size")
			}
			name := string(raw[:len(raw)-1])
			h := sha256.New()
			if copied, err := io.CopyBuffer(h, io.LimitReader(record, size), buf); err != nil {
				return nil, err
			} else if copied != size {
				return nil, io.ErrUnexpectedEOF
			}
			entry := resource{Size: size, SHA256: hex.EncodeToString(h.Sum(nil))}
			if old, ok := m[name]; ok && old != entry {
				return nil, errors.New("conflicting duplicate resource")
			}
			m[name] = entry
		default:
			return nil, errors.New("invalid resource flag")
		}
		if _, err := io.Copy(io.Discard, record); err != nil {
			return nil, err
		}
		if record.N != 0 {
			return nil, io.ErrUnexpectedEOF
		}
	}
	if len(m) == 0 {
		return nil, errors.New("empty resource archive")
	}
	return m, nil
}

type rscState struct {
	Version       int
	Published     time.Time
	Baseline      manifest
	Current       manifest
	UploadPending bool `json:",omitempty"`
}

func (m manifest) changesFrom(base manifest) (int, int64) {
	var count int
	var bytes int64
	for k, v := range m {
		if v != base[k] {
			count++
			bytes += v.Size
		}
	}
	return count, bytes
}

func (policy RscPolicy) rotate(s rscState) bool {
	if !policy.AutoRotate || len(s.Baseline) == 0 || s.Current == nil {
		return false
	}
	count, size := s.Current.changesFrom(s.Baseline)
	return size >= int64(policy.RotateBytes) || count*100 >= policy.RotatePercent*len(s.Baseline)
}

func (s *Spec) sharedRscPrefix() string {
	return "rsc-shared/" + s.ServerID + "/"
}

func (s *Spec) sharedRscKey(version int) string {
	if version == 0 {
		return s.sharedRscPrefix() + "rsc.zip"
	}
	return s.sharedRscPrefix() + "v" + strconv.Itoa(version) + "/rsc.zip"
}

// Only canonical version keys for this server participate in recovery and cleanup.
func (p *Pipeline) rscVersions(ctx context.Context) ([]int, error) {
	prefix := p.spec.sharedRscPrefix() + "v"
	keys, err := p.deps.CDNStore.List(ctx, prefix)
	if err != nil {
		return nil, err
	}
	var versions []int
	for key := range keys {
		v, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(key, prefix), "/rsc.zip"))
		if err == nil && v > 0 && key == p.spec.sharedRscKey(v) {
			versions = append(versions, v)
		}
	}
	slices.Sort(versions)
	return versions, nil
}

// Keep the active package and its two most recent predecessors, even
// when an operator has skipped version numbers.
func (p *Pipeline) pruneRsc(ctx context.Context, current int) error {
	const keep = 3
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	versions, err := p.rscVersions(ctx)
	if err != nil {
		return err
	}
	if len(versions) == 0 || versions[len(versions)-1] != current {
		return errors.New("latest stored RSC version does not match the published version")
	}
	for _, v := range versions[:max(0, len(versions)-keep)] {
		key := p.spec.sharedRscKey(v)
		if err := p.deps.CDNStore.Delete(ctx, key); err != nil {
			return err
		}
		p.em.Log("Removed old RSC package "+key, "")
	}
	return nil
}

// The manager serializes builds per server. Pick the URL before compiling,
// using only the previous successful publication to decide on rotation.
func (p *Pipeline) prepareRsc(ctx context.Context) error {
	if !p.deps.PerServerRsc || p.spec.CDN.Upload == nil {
		return nil
	}
	if p.deps.CDNStore == nil {
		return errors.New("RSC upload requires object storage")
	}
	policy := p.deps.RscPolicy
	name := "shared.json"
	if policy.AutoRotate {
		name = "versioned.json"
	}
	if p.paths.RscDir == "" {
		return errors.New("missing RSC state directory")
	}
	p.statePath = filepath.Join(p.paths.RscDir, name)
	data, err := os.ReadFile(p.statePath)
	if err == nil {
		if err := json.Unmarshal(data, &p.state); err != nil {
			return fmt.Errorf("read RSC state: %w", err)
		}
		if len(p.state.Baseline) == 0 || len(p.state.Current) == 0 || (policy.AutoRotate && p.state.Version < 1) {
			return errors.New("invalid RSC state")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if !policy.AutoRotate {
		p.spec = p.spec.withServerRsc(0)
		return nil
	}
	version := p.state.Version
	if version == 0 {
		// Avoid reusing a cached name if the local volume was replaced.
		versions, err := p.rscVersions(ctx)
		if err != nil {
			return err
		}
		if len(versions) > 0 {
			version = versions[len(versions)-1]
		}
		version++
	} else if policy.rotate(p.state) {
		version++
	}
	if version <= 0 {
		return errors.New("RSC version overflow")
	}
	version = max(version, policy.MinVersion)
	if version != p.state.Version {
		p.state = rscState{Version: version}
	}
	p.spec = p.spec.withServerRsc(version)
	p.em.Log("Selected "+p.spec.CDN.Upload.RscKey, "")
	return nil
}

func (p *Pipeline) saveState(s rscState) error {
	if err := os.MkdirAll(filepath.Dir(p.statePath), 0700); err != nil {
		return err
	}
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	tmp := p.statePath + ".tmp"
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, p.statePath)
}

func (p *Pipeline) publishRsc(ctx context.Context) error {
	if p.statePath == "" {
		return p.uploadRsc(ctx)
	}
	key := p.spec.CDN.Upload.RscKey
	s := p.state
	if len(p.resources) == 0 {
		return errors.New("missing RSC manifest")
	}
	if !s.UploadPending && maps.Equal(s.Current, p.resources) {
		keys, err := p.deps.CDNStore.List(ctx, key)
		if err != nil {
			return err
		}
		if _, ok := keys[key]; ok {
			p.em.Log("Skipping unchanged "+key, "")
			return nil
		}
	}
	// A failed PUT can still reach storage. Invalidate the skip decision
	// before overwriting so retries and reversions always republish.
	if s.Current != nil && !s.UploadPending {
		s.UploadPending = true
		if err := p.saveState(s); err != nil {
			return err
		}
	}
	if err := p.uploadRsc(ctx); err != nil {
		return err
	}
	newVersion := s.Baseline == nil
	if newVersion {
		s.Baseline = p.resources
		s.Published = p.deps.Now().UTC()
	}
	s.UploadPending = false
	s.Current = p.resources
	if err := p.saveState(s); err != nil {
		return err
	}
	if newVersion && s.Version > 0 {
		if err := p.pruneRsc(ctx, s.Version); err != nil {
			p.em.Log("Warning: RSC cleanup failed: "+err.Error(), "")
		}
	}
	count, size := s.Current.changesFrom(s.Baseline)
	p.em.Log(fmt.Sprintf("%s: %d resources, %d new or modified (%d bytes) since baseline", key, len(s.Current), count, size), "")
	if p.deps.RscPolicy.rotate(s) {
		p.em.Log("RSC rotation scheduled for next build", "")
	}
	return nil
}
