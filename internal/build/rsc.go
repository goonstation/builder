package build

import (
	"archive/zip"
	"bufio"
	"bytes"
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
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"goonstation-builder/internal/objstore"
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

// rscPacksFile, in the game repository, lists the resources to move from the
// core RSC into background RSCs. See README.md.
const rscPacksFile = "tools/rsc_packs.txt"

var rscPackName = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)

// rscPack is one published RSC: core or background.
type rscPack struct {
	name      string   // empty for the core RSC
	paths     []string // normalized; a trailing "/" covers a directory
	file      string   // archive name in OutDir
	key       string   // object key selected for this build
	statePath string
	state     rscState
	resources manifest
}

func rscPath(name string) string {
	return strings.ToLower(strings.ReplaceAll(name, `\`, "/"))
}

// readRscPacks returns the core RSC followed by any background RSCs.
func readRscPacks(repoDir string) ([]*rscPack, error) {
	packs := []*rscPack{{file: ArtifactRsc}}
	f, err := os.OpenInRoot(repoDir, rscPacksFile)
	if errors.Is(err, os.ErrNotExist) {
		return packs, nil
	} else if err != nil {
		return nil, err
	}
	defer f.Close()
	lines := bufio.NewScanner(f)
	for lines.Scan() {
		line := strings.TrimSpace(lines.Text())
		if line == "" || line[0] == '#' {
			continue
		}
		name, path, _ := strings.Cut(line, " ")
		path = strings.TrimSpace(path)
		if !rscPackName.MatchString(name) || name == "core" || path == "" {
			return nil, fmt.Errorf("%s: want an RSC name and a resource path, got %q", rscPacksFile, line)
		}
		i := slices.IndexFunc(packs, func(k *rscPack) bool { return k.name == name })
		if i < 0 {
			i = len(packs)
			packs = append(packs, &rscPack{name: name, file: "rsc-" + name + ".zip"})
		}
		packs[i].paths = append(packs[i].paths, rscPath(path))
	}
	return packs, lines.Err()
}

// packFor returns the first background RSC covering a resource, or core.
func (p *Pipeline) packFor(resource string) *rscPack {
	resource = rscPath(resource)
	for _, k := range p.rsc[1:] {
		for _, path := range k.paths {
			if resource == path || strings.HasSuffix(path, "/") && strings.HasPrefix(resource, path) {
				return k
			}
		}
	}
	return p.rsc[0]
}

// readManifest copies the records of the resources to keep to dst verbatim
// and returns their manifest.
//
// BYOND 516 records start with a little-endian length (excluding the
// length and live flag), then the live flag. Live records contain a type,
// checksum, two timestamps, payload size, NUL-terminated path and payload.
// Incremental compiles can leave unused records and trailing padding.
func readManifest(src io.Reader, dst io.Writer, keep func(name string) bool) (manifest, error) {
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
		w := io.Discard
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
			if !keep(name) {
				break
			}
			w = dst
			if _, err := w.Write(slices.Concat(head[:], meta[:], raw)); err != nil {
				return nil, err
			}
			h := sha256.New()
			if copied, err := io.CopyBuffer(io.MultiWriter(h, w), io.LimitReader(record, size), buf); err != nil {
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
		if _, err := io.Copy(w, record); err != nil {
			return nil, err
		}
		if record.N != 0 {
			return nil, io.ErrUnexpectedEOF
		}
	}
	if len(m) == 0 {
		return nil, errors.New("no resources")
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

func (s *Spec) sharedRscPrefix(pack string) string {
	if pack != "" {
		pack = "background/" + pack
	}
	return path.Join("rsc-shared", s.ServerID, pack) + "/"
}

func (s *Spec) sharedRscKey(pack string, version int) string {
	if version == 0 {
		return s.sharedRscPrefix(pack) + "rsc.zip"
	}
	return s.sharedRscPrefix(pack) + "v" + strconv.Itoa(version) + "/rsc.zip"
}

// rscDoneKey holds the empty RSC that ends BACKGROUND_RSC_URLS.
func (s *Spec) rscDoneKey() string {
	return s.sharedRscPrefix("") + "background/done.zip"
}

// Only canonical version keys for this RSC participate in recovery and cleanup.
func (p *Pipeline) rscVersions(ctx context.Context, pack string) ([]int, error) {
	prefix := p.spec.sharedRscPrefix(pack) + "v"
	keys, err := p.deps.CDNStore.List(ctx, prefix)
	if err != nil {
		return nil, err
	}
	var versions []int
	for key := range keys {
		v, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(key, prefix), "/rsc.zip"))
		if err == nil && v > 0 && key == p.spec.sharedRscKey(pack, v) {
			versions = append(versions, v)
		}
	}
	slices.Sort(versions)
	return versions, nil
}

// Keep the active package and its two most recent predecessors, even
// when an operator has skipped version numbers.
func (p *Pipeline) pruneRsc(ctx context.Context, pack string, current int) error {
	const keep = 3
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	versions, err := p.rscVersions(ctx, pack)
	if err != nil {
		return err
	}
	if len(versions) == 0 || versions[len(versions)-1] != current {
		return errors.New("latest stored RSC version does not match the published version")
	}
	for _, v := range versions[:max(0, len(versions)-keep)] {
		key := p.spec.sharedRscKey(pack, v)
		if err := p.deps.CDNStore.Delete(ctx, key); err != nil {
			return err
		}
		p.em.Log("Removed old RSC package "+key, "")
	}
	return nil
}

// The manager serializes builds per server. Pick the URLs before compiling,
// but after test merges, which can change rscPacksFile.
func (p *Pipeline) prepareRsc(ctx context.Context) error {
	if !p.deps.PerServerRsc || p.spec.CDN.Upload == nil {
		return nil
	}
	if p.deps.CDNStore == nil {
		return errors.New("RSC upload requires object storage")
	}
	if p.paths.RscDir == "" {
		return errors.New("missing RSC state directory")
	}
	packs, err := readRscPacks(p.paths.RepoDir)
	if err != nil {
		return err
	}
	var keys []string
	for _, k := range packs {
		if err := p.selectRsc(ctx, k); err != nil {
			return err
		}
		keys = append(keys, k.key)
	}
	p.rsc = packs
	p.spec = p.spec.withServerRsc(keys[0], keys[1:])
	return nil
}

// selectRsc uses only the RSC's previous successful publication to
// decide on rotation.
func (p *Pipeline) selectRsc(ctx context.Context, k *rscPack) error {
	policy := p.deps.RscPolicy
	name := "shared.json"
	if policy.AutoRotate {
		name = "versioned.json"
	}
	k.statePath = filepath.Join(p.paths.RscDir, k.name, name)
	data, err := os.ReadFile(k.statePath)
	if err == nil {
		if err := json.Unmarshal(data, &k.state); err != nil {
			return fmt.Errorf("read RSC state: %w", err)
		}
		if len(k.state.Baseline) == 0 || len(k.state.Current) == 0 || (policy.AutoRotate && k.state.Version < 1) {
			return errors.New("invalid RSC state")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if !policy.AutoRotate {
		k.key = p.spec.sharedRscKey(k.name, 0)
		return nil
	}
	version := k.state.Version
	if version == 0 {
		// Avoid reusing a cached name if the local volume was replaced.
		versions, err := p.rscVersions(ctx, k.name)
		if err != nil {
			return err
		}
		if len(versions) > 0 {
			version = versions[len(versions)-1]
		}
		version++
	} else if policy.rotate(k.state) {
		version++
	}
	if version <= 0 {
		return errors.New("RSC version overflow")
	}
	version = max(version, policy.MinVersion)
	if version != k.state.Version {
		k.state = rscState{Version: version}
	}
	k.key = p.spec.sharedRscKey(k.name, version)
	p.em.Log("Selected "+k.key, "")
	return nil
}

func (k *rscPack) saveState(s rscState) error {
	if err := os.MkdirAll(filepath.Dir(k.statePath), 0700); err != nil {
		return err
	}
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	tmp := k.statePath + ".tmp"
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, k.statePath)
}

func (p *Pipeline) publishRsc(ctx context.Context) error {
	if len(p.rsc) == 0 {
		return p.uploadRsc(ctx, p.spec.CDN.Upload.RscKey, ArtifactRsc)
	}
	for _, k := range p.rsc {
		if err := p.publishPack(ctx, k); err != nil {
			return err
		}
	}
	if len(p.rsc) == 1 {
		return nil
	}
	var done bytes.Buffer
	zw := zip.NewWriter(&done)
	if _, err := zw.Create("goonstation.rsc"); err != nil {
		return err
	}
	if err := zw.Close(); err != nil {
		return err
	}
	return p.putWithRetry(ctx, p.spec.rscDoneKey(), bytes.NewReader(done.Bytes()), int64(done.Len()), objstore.PutOptions{
		ContentType: "application/zip", CacheControl: immutableCache,
	})
}

func (p *Pipeline) publishPack(ctx context.Context, k *rscPack) error {
	key := k.key
	s := k.state
	if len(k.resources) == 0 {
		return errors.New("missing RSC manifest")
	}
	if !s.UploadPending && maps.Equal(s.Current, k.resources) {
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
		if err := k.saveState(s); err != nil {
			return err
		}
	}
	if err := p.uploadRsc(ctx, key, k.file); err != nil {
		return err
	}
	newVersion := s.Baseline == nil
	if newVersion {
		s.Baseline = k.resources
		s.Published = p.deps.Now().UTC()
	}
	s.UploadPending = false
	s.Current = k.resources
	if err := k.saveState(s); err != nil {
		return err
	}
	if newVersion && s.Version > 0 {
		if err := p.pruneRsc(ctx, k.name, s.Version); err != nil {
			p.em.Log("Warning: RSC cleanup failed: "+err.Error(), "")
		}
	}
	count, size := s.Current.changesFrom(s.Baseline)
	p.em.Log(fmt.Sprintf("%s: %d resources, %d new or modified (%d bytes) since baseline", key, len(s.Current), count, size), "")
	if p.deps.RscPolicy.rotate(s) {
		p.em.Log(key+": rotation scheduled for next build", "")
	}
	return nil
}
