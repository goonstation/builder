package build

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"goonstation-builder/internal/objstore"
)

// CDNStore is the object storage the CDN files are uploaded to
// (*objstore.Client in production).
type CDNStore interface {
	Delete(ctx context.Context, key string) error
	List(ctx context.Context, prefix string) (map[string]struct{}, error)
	Put(ctx context.Context, key string, body io.ReadSeeker, size int64, opts objstore.PutOptions) error
}

// immutableCache applies to hashed assets and build-specific archives.
const immutableCache = "public, max-age=31536000, immutable"

const (
	uploadWorkers  = 8
	uploadAttempts = 3
)

// cdnUploadSkip are build outputs that aren't uploaded: nothing reads the
// CDN's copy of the manifest (the game ships cdn-manifest.json).
var cdnUploadSkip = map[string]bool{"manifest.json": true}

// contentTypes covers what the browserassets build emits, so content types
// don't depend on the container's mime database.
var contentTypes = map[string]string{
	".css":   "text/css; charset=utf-8",
	".js":    "text/javascript; charset=utf-8",
	".mjs":   "text/javascript; charset=utf-8",
	".map":   "application/json",
	".json":  "application/json",
	".html":  "text/html; charset=utf-8",
	".htm":   "text/html; charset=utf-8",
	".txt":   "text/plain; charset=utf-8",
	".svg":   "image/svg+xml",
	".png":   "image/png",
	".jpg":   "image/jpeg",
	".jpeg":  "image/jpeg",
	".gif":   "image/gif",
	".webp":  "image/webp",
	".avif":  "image/avif",
	".ico":   "image/x-icon",
	".bmp":   "image/bmp",
	".woff":  "font/woff",
	".woff2": "font/woff2",
	".ttf":   "font/ttf",
	".otf":   "font/otf",
	".eot":   "application/vnd.ms-fontobject",
	".ogg":   "audio/ogg",
	".mp3":   "audio/mpeg",
	".wav":   "audio/wav",
	".mp4":   "video/mp4",
	".webm":  "video/webm",
	".zip":   "application/zip",
	".wasm":  "application/wasm",
}

func contentType(name string) string {
	ext := strings.ToLower(path.Ext(name))
	if t, ok := contentTypes[ext]; ok {
		return t
	}
	if t := mime.TypeByExtension(ext); t != "" {
		return t
	}
	return "application/octet-stream"
}

// withServerRsc adjusts a validated request for this pipeline only.
func (s Spec) withServerRsc(key string, packKeys []string) *Spec {
	up := *s.CDN.Upload
	u, _ := url.Parse(s.CDN.PreloadRscURL) // checked by Spec.Validate
	prefix, ok := strings.CutSuffix(u.Path, "/"+up.RscKey)
	if !ok {
		prefix = ""
	}
	urlFor := func(key string) string {
		u.Path = prefix + "/" + key
		return u.String()
	}
	s.CDN.PreloadRscURL = urlFor(key)
	for _, k := range packKeys {
		s.CDN.BackgroundRscURLs = append(s.CDN.BackgroundRscURLs, urlFor(k))
	}
	if len(packKeys) > 0 {
		// The client freezes until the last RSC in the list has downloaded.
		// Ending with an empty one lets the rest download in the background.
		// Its URL changes whenever theirs do, so it's never skipped as already cached.
		sum := sha256.Sum256([]byte(strings.Join(packKeys, "\n")))
		q := u.Query()
		q.Set("packs", hex.EncodeToString(sum[:8]))
		u.RawQuery = q.Encode()
		s.CDN.BackgroundRscURLs = append(s.CDN.BackgroundRscURLs, urlFor(s.rscDoneKey()))
	}
	up.RscKey = key
	s.CDN.Upload = &up
	return &s
}

// uploadCdn uploads this build's CDN assets (full builds) and rsc.zip to
// object storage. Assets already in the bucket are skipped, like the old
// `rsync --ignore-existing` deploy.
func (p *Pipeline) uploadCdn(ctx context.Context) error {
	up := p.spec.CDN.Upload
	if up == nil {
		return nil
	}
	if p.deps.CDNStore == nil {
		return errors.New("CDN upload requested but object storage is not configured")
	}
	p.em.Log("Uploading CDN files", "CDN Upload")

	if !p.spec.MapSwitch {
		if err := p.uploadAssets(ctx, up.AssetsPrefix); err != nil {
			return err
		}
	}

	return p.publishRsc(ctx)
}
func (p *Pipeline) uploadRsc(ctx context.Context, key, file string) error {
	p.em.Log("Uploading "+key, "")
	rsc, err := os.Open(filepath.Join(p.paths.OutDir, file))
	if err != nil {
		return err
	}
	defer rsc.Close()
	fi, err := rsc.Stat()
	if err != nil {
		return err
	}
	start := time.Now()
	cache := immutableCache
	if p.deps.PerServerRsc {
		cache = "public, no-cache"
	}
	if err := p.putWithRetry(ctx, key, rsc, fi.Size(), objstore.PutOptions{
		ContentType: "application/zip", CacheControl: cache,
	}); err != nil {
		return err
	}
	p.em.Log(fmt.Sprintf("Uploaded %s (%s) in %s", key, formatBytes(fi.Size()), time.Since(start).Round(100*time.Millisecond)), "")
	return nil
}

type assetFile struct {
	rel  string // path inside browserassets/build, slash-separated
	info fs.FileInfo
}

func (p *Pipeline) uploadAssets(ctx context.Context, prefix string) error {
	cdnRoot, err := os.OpenRoot(p.paths.CdnDir)
	if errors.Is(err, os.ErrNotExist) {
		p.em.Log("No CDN assets were built", "")
		return nil
	}
	if err != nil {
		return err
	}
	defer cdnRoot.Close()
	const base = "browserassets/build"
	if !rootIsDir(cdnRoot, base) {
		p.em.Log("No CDN assets were built", "")
		return nil
	}

	files, err := listAssets(ctx, cdnRoot, base)
	if err != nil {
		return err
	}

	p.em.Log("Checking which assets are already uploaded", "")
	existing, err := p.deps.CDNStore.List(ctx, prefix)
	if err != nil {
		return err
	}
	var todo []assetFile
	for _, f := range files {
		if _, ok := existing[prefix+f.rel]; !ok {
			todo = append(todo, f)
		}
	}
	p.em.Log(fmt.Sprintf("%d assets, %d new", len(files), len(todo)), "")

	start := time.Now()
	var (
		mu    sync.Mutex
		total int64
		first error
	)
	work := make(chan assetFile)
	upCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	for range min(uploadWorkers, len(todo)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for f := range work {
				err := p.uploadAsset(upCtx, cdnRoot, base, prefix, f)
				mu.Lock()
				if err != nil && first == nil {
					first = err
					cancel()
				}
				if err == nil {
					total += f.info.Size()
				}
				mu.Unlock()
			}
		}()
	}
feed:
	for _, f := range todo {
		select {
		case work <- f:
		case <-upCtx.Done():
			break feed
		}
	}
	close(work)
	wg.Wait()

	if err := ctx.Err(); err != nil {
		return err
	}
	if first != nil {
		return first
	}
	if len(todo) > 0 {
		p.em.Log(fmt.Sprintf("Uploaded %d assets (%s) in %s", len(todo), formatBytes(total), time.Since(start).Round(100*time.Millisecond)), "")
	}
	return cdnRoot.RemoveAll(base)
}

// listAssets walks base inside root (the build user's workspace, so through
// the root only) and returns its regular files. Symlinks and special files
// are skipped.
func listAssets(ctx context.Context, root *os.Root, base string) ([]assetFile, error) {
	var files []assetFile
	var walk func(rel string) error
	walk = func(rel string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		dir := base
		if rel != "" {
			dir = base + "/" + rel
		}
		entries, err := rootReadDir(root, dir)
		if err != nil {
			return err
		}
		for _, e := range entries {
			name := e.Name()
			child := name
			if rel != "" {
				child = rel + "/" + name
			}
			fi, err := root.Lstat(base + "/" + child)
			if err != nil {
				return err
			}
			switch {
			case fi.IsDir():
				if err := walk(child); err != nil {
					return err
				}
			case fi.Mode().IsRegular():
				if rel == "" && cdnUploadSkip[name] {
					continue
				}
				if !validAssetPath(child) {
					return fmt.Errorf("CDN asset has an unsupported name: %q", child)
				}
				files = append(files, assetFile{rel: child, info: fi})
			}
		}
		return nil
	}
	if err := walk(""); err != nil {
		return nil, err
	}
	sort.Slice(files, func(i, j int) bool { return files[i].rel < files[j].rel })
	return files, nil
}

// validAssetPath rejects names that would make odd object keys.
func validAssetPath(rel string) bool {
	if !utf8.ValidString(rel) || len(rel) > 900 {
		return false
	}
	for _, r := range rel {
		if r < 0x20 || r == 0x7f || r == '\\' {
			return false
		}
	}
	return true
}

func (p *Pipeline) uploadAsset(ctx context.Context, root *os.Root, base, prefix string, f assetFile) error {
	file, err := root.Open(base + "/" + f.rel)
	if err != nil {
		return err
	}
	defer file.Close()
	// The build user could swap the file since the walk; only upload what was seen.
	if fi, err := file.Stat(); err != nil {
		return err
	} else if !os.SameFile(f.info, fi) || !fi.Mode().IsRegular() {
		return fmt.Errorf("CDN asset changed while uploading: %s", f.rel)
	}
	return p.putWithRetry(ctx, prefix+f.rel, file, f.info.Size(), objstore.PutOptions{
		ContentType: contentType(f.rel), CacheControl: immutableCache,
	})
}

func (p *Pipeline) putWithRetry(ctx context.Context, key string, body io.ReadSeeker, size int64, opts objstore.PutOptions) error {
	var err error
	for attempt := 1; attempt <= uploadAttempts; attempt++ {
		if _, serr := body.Seek(0, io.SeekStart); serr != nil {
			return serr
		}
		err = p.deps.CDNStore.Put(ctx, key, body, size, opts)
		if err == nil || ctx.Err() != nil {
			break
		}
		var se *objstore.Error
		if errors.As(err, &se) && se.Status/100 == 4 && se.Status != 429 {
			break // not worth retrying (auth, bad request)
		}
		if attempt < uploadAttempts {
			select {
			case <-time.After(time.Duration(attempt) * time.Second):
			case <-ctx.Done():
			}
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return fmt.Errorf("upload %s: %w", key, err)
	}
	return nil
}

func formatBytes(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}
