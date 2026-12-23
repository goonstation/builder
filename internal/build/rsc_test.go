package build

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"goonstation-builder/internal/objstore"
)

func rscRecord(name, content string, timestamp byte) []byte {
	record := make([]byte, 22)
	record[4] = 1
	record[5] = 6
	record[10] = timestamp
	binary.LittleEndian.PutUint32(record[18:], uint32(len(content)))
	record = append(record, name...)
	record = append(record, 0)
	record = append(record, content...)
	binary.LittleEndian.PutUint32(record, uint32(len(record)-5))
	return record
}

func TestReadManifest(t *testing.T) {
	all := func(string) bool { return true }
	a := rscRecord("a", "abc", 1)
	padded := append(rscRecord("a", "abc", 2), 1, 2)
	binary.LittleEndian.PutUint32(padded, uint32(len(padded)-5))
	unused := []byte{2, 0, 0, 0, 0, 1, 2}
	data := bytes.Join([][]byte{a, unused, rscRecord("b", "other", 1), padded}, nil)
	var kept bytes.Buffer
	m, err := readManifest(bytes.NewReader(data), &kept, func(name string) bool { return name == "a" })
	if err != nil || len(m) != 1 || m["a"] != (resource{Size: 3, SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte("abc")))}) {
		t.Fatalf("manifest %v, err %v", m, err)
	}
	if !bytes.Equal(kept.Bytes(), slices.Concat(a, padded)) {
		t.Fatal("records not copied verbatim")
	}
	for i, bad := range [][]byte{nil, unused, a[:4], a[:10], a[:len(a)-1], padded[:len(padded)-1], rscRecord("", "abc", 1), append(a, rscRecord("a", "def", 1)...), {0xff, 0xff, 0xff, 0xff, 0}} {
		if _, err := readManifest(bytes.NewReader(bad), io.Discard, all); err == nil {
			t.Errorf("accepted invalid archive %d", i)
		}
	}
}

func TestRscPacks(t *testing.T) {
	store := newFakeStore()
	stateDir, repoDir := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(repoDir, rscPacksFile), "# comment\nmusic sound/instruments/\nfx icons/big.dmi\nmusic SOUND/Radio Song.ogg\n", 0o644)
	policy := RscPolicy{AutoRotate: true, RotateBytes: 6, RotatePercent: 100}
	// build returns the query that ends BACKGROUND_RSC_URLS.
	build := func(instrument string, want ...string) string {
		t.Helper()
		spec := validSpec()
		spec.MapSwitch = true
		spec.CDN.Upload = &CDNUpload{AssetsPrefix: "main1/", RscKey: "rsc/main1/1234.zip"}
		spec.CDN.PreloadRscURL = "https://cdn.test/" + spec.CDN.Upload.RscKey
		paths := Paths{RepoDir: repoDir, RscDir: stateDir, OutDir: t.TempDir()}
		p := NewPipeline(spec, paths, Deps{PerServerRsc: true, RscPolicy: policy, CDNStore: store}, &fakeEmitter{})
		if err := p.prepareRsc(t.Context()); err != nil {
			t.Fatal(err)
		}
		urls := make([]string, len(want))
		for i, key := range want {
			urls[i] = `"https://cdn.test/` + key + `"`
		}
		defines := GenerateDefines(p.spec, DefinesInput{})
		_, rest, ok := strings.Cut(defines, "#define BACKGROUND_RSC_URLS list("+strings.Join(urls[1:], ", ")+`, "https://cdn.test/rsc-shared/main1/background/done.zip?packs=`)
		done, _, ok2 := strings.Cut(rest, "\")\n")
		if !strings.Contains(defines, "#define PRELOAD_RSC_URL "+urls[0]+"\n") || !ok || !ok2 || done == "" {
			t.Fatalf("want %v, got\n%s", want, defines)
		}
		core1, core2 := rscRecord(`icons\small.dmi`, "core", 1), rscRecord("sound/instrumentsx.ogg", "core", 1)
		music1, music2 := rscRecord(`Sound\Instruments\a.ogg`, instrument, 1), rscRecord("sound/radio song.ogg", "song", 1)
		fx := rscRecord("icons/big.dmi", "fx", 1)
		records := map[string][]byte{want[0]: append(core1, core2...), want[1]: append(music1, music2...), want[2]: fx}
		writeFile(t, filepath.Join(paths.OutDir, "game.rsc"), string(bytes.Join([][]byte{core1, music1, fx, core2, music2}, nil)), 0o600)
		root, err := os.OpenRoot(paths.OutDir)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		if err := p.zipRsc(root, "game.rsc", "goonstation.rsc", filepath.Join(paths.OutDir, ArtifactRsc)); err != nil {
			t.Fatal(err)
		}
		clear(store.puts)
		if err := p.uploadCdn(t.Context()); err != nil {
			t.Fatal(err)
		}
		records["rsc-shared/main1/background/done.zip"] = nil
		for key, raw := range records {
			obj, ok := store.puts[key]
			if !ok {
				continue
			}
			z, err := zip.NewReader(strings.NewReader(obj.body), int64(len(obj.body)))
			if err != nil || len(z.File) != 1 || z.File[0].Name != "goonstation.rsc" {
				t.Fatalf("%s: bad archive", key)
			}
			r, err := z.File[0].Open()
			if err != nil {
				t.Fatal(err)
			}
			if got, err := io.ReadAll(r); err != nil || !bytes.Equal(got, raw) {
				t.Fatalf("%s: wrong records", key)
			}
		}
		return done
	}
	core, music, fx := "rsc-shared/main1/v1/rsc.zip", "rsc-shared/main1/background/music/v1/rsc.zip", "rsc-shared/main1/background/fx/v1/rsc.zip"
	done := build("abc", core, music, fx)
	if len(store.puts) != 4 {
		t.Fatalf("uploaded %v", store.puts)
	}
	if build("abcdef", core, music, fx) != done {
		t.Fatal("unchanged URLs changed the final RSC URL")
	}
	if _, ok := store.puts[music]; !ok || len(store.puts) != 2 { // and done.zip
		t.Fatalf("uploaded %v", store.puts)
	}
	// Only the changed RSC rotates, and the final RSC URL follows it.
	if build("abcdef", core, "rsc-shared/main1/background/music/v2/rsc.zip", fx) == done {
		t.Fatal("rotation kept the final RSC URL")
	}

	writeFile(t, filepath.Join(repoDir, rscPacksFile), "fx icons/missing.dmi\n", 0o644)
	p := NewPipeline(validSpec(), Paths{RepoDir: repoDir, RscDir: t.TempDir(), OutDir: t.TempDir()}, Deps{PerServerRsc: true, RscPolicy: policy, CDNStore: store}, &fakeEmitter{})
	p.spec.CDN.Upload = &CDNUpload{AssetsPrefix: "main1/", RscKey: "rsc/main1/1234.zip"}
	if err := p.prepareRsc(t.Context()); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(p.paths.OutDir, "game.rsc"), string(rscRecord("icons/small.dmi", "core", 1)), 0o600)
	root, err := os.OpenRoot(p.paths.OutDir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := p.zipRsc(root, "game.rsc", "goonstation.rsc", filepath.Join(p.paths.OutDir, ArtifactRsc)); err == nil || !strings.Contains(err.Error(), `rsc-fx.zip: no resources`) {
		t.Fatalf("empty RSC: %v", err)
	}
	for _, bad := range []string{"core icons/x.dmi", "Music icons/x.dmi", "music", "../x icons/x.dmi"} {
		writeFile(t, filepath.Join(repoDir, rscPacksFile), bad+"\n", 0o644)
		if _, err := readRscPacks(repoDir); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestRscThresholds(t *testing.T) {
	s := rscState{Baseline: manifest{}, Current: manifest{}}
	for i := range 10 {
		s.Baseline[fmt.Sprint(i)] = resource{Size: 1}
	}
	policy := RscPolicy{AutoRotate: true, RotateBytes: 20, RotatePercent: 20}
	s.Current["0"] = resource{Size: 19}
	if policy.rotate(s) {
		t.Fatal("removals counted towards threshold")
	}
	s.Current["added"] = resource{Size: 0, SHA256: "abc"}
	if !policy.rotate(s) {
		t.Fatal("20% should rotate")
	}
	delete(s.Current, "added")
	s.Current["0"] = resource{Size: 20}
	if !policy.rotate(s) {
		t.Fatal("20 bytes should rotate")
	}
}

func TestRscPublication(t *testing.T) {
	store := newFakeStore()
	dir := t.TempDir()
	policy := RscPolicy{AutoRotate: true, RotateBytes: 6, RotatePercent: 100}
	const base = "rsc-shared/main1/"
	build := func(version int, a, b string, wantPut, fail bool) {
		t.Helper()
		key := fmt.Sprintf("%sv%d/rsc.zip", base, version)
		spec := validSpec()
		spec.MapSwitch = true
		spec.CDN.Upload = &CDNUpload{AssetsPrefix: "main1/", RscKey: "rsc/main1/1234.zip"}
		spec.CDN.PreloadRscURL = "https://cdn.test/" + spec.CDN.Upload.RscKey
		paths := Paths{RscDir: dir, OutDir: t.TempDir()}
		p := NewPipeline(spec, paths, Deps{PerServerRsc: true, RscPolicy: policy, CDNStore: store}, &fakeEmitter{})
		if err := p.prepareRsc(t.Context()); err != nil {
			t.Fatal(err)
		}
		if p.spec.CDN.Upload.RscKey != key || !strings.Contains(GenerateDefines(p.spec, DefinesInput{}), `#define PRELOAD_RSC_URL "https://cdn.test/`+key+`"`) {
			t.Fatalf("want %s, got %s", key, p.spec.CDN.PreloadRscURL)
		}
		raw := bytes.Join([][]byte{rscRecord("a", a, byte(len(store.listed))), rscRecord("b", b, 2), rscRecord("c", "fixed", 3)}, nil)
		writeFile(t, filepath.Join(paths.OutDir, "game.rsc"), string(raw), 0600)
		root, err := os.OpenRoot(paths.OutDir)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		file := filepath.Join(paths.OutDir, ArtifactRsc)
		if err := p.zipRsc(root, "game.rsc", "goonstation.rsc", file); err != nil {
			t.Fatal(err)
		}
		z, err := zip.OpenReader(file)
		if err != nil {
			t.Fatal(err)
		}
		defer z.Close()
		r, err := z.File[0].Open()
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		if got, err := io.ReadAll(r); err != nil || !bytes.Equal(raw, got) {
			t.Fatal("RSC artifact changed")
		}
		clear(store.puts)
		if fail {
			store.failures[key] = 1
			store.err = &objstore.Error{Status: 403}
		}
		err = p.uploadCdn(t.Context())
		if fail {
			if err == nil {
				t.Fatal("expected failed upload")
			}
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		obj, put := store.puts[key]
		if put != wantPut || (put && obj.opts.CacheControl != "public, no-cache") {
			t.Fatalf("%s: PUT=%v, want %v", key, put, wantPut)
		}

	}
	build(1, "aaa", "bbb", true, false)
	build(1, "aaa", "bbb", false, false)
	delete(store.existing, base+"v1/rsc.zip")
	build(1, "aaa", "bbb", true, false)
	build(1, "AAA", "bbb", true, false)
	build(1, "AAA", "BBB", false, true)
	build(1, "AAA", "BBB", true, false) // six bytes since original baseline
	build(2, "AAA", "BBB", false, true)
	build(2, "AAA", "BBB", true, false)
	build(2, "AAA", "BBB", false, false)
	policy.MinVersion = 9
	build(9, "AAA", "BBB", true, false)
	build(9, "AAA", "BBB", false, false)
	dir = t.TempDir() // state lost, avoid reusing version 9
	build(10, "AAA", "BBB", false, true)
	if len(store.deleted) != 0 {
		t.Fatalf("deleted before successful rotation: %v", store.deleted)
	}
	build(10, "AAA", "BBB", true, false)
	if len(store.deleted) != 1 || store.deleted[0] != base+"v1/rsc.zip" {
		t.Fatalf("deleted %v", store.deleted)
	}
	policy.MinVersion = 11
	store.deleteErr = &objstore.Error{Status: 403}
	build(11, "AAA", "BBB", true, false)
	build(11, "AAA", "BBB", false, false)
	store.deleteErr = nil
	policy.MinVersion = 12
	build(12, "AAA", "BBB", true, false)
	if strings.Join(store.deleted, ",") != base+"v1/rsc.zip,"+base+"v2/rsc.zip,"+base+"v9/rsc.zip" {
		t.Fatalf("deleted %v", store.deleted)
	}
}

func TestPruneRscScope(t *testing.T) {
	const base = "rsc-shared/main1/"
	protected := []string{
		"rsc/main1/1234.zip", "rsc/main1/rsc-v1.zip", "rsc-shared/main2/v1/rsc.zip",
		base + "rsc.zip", base + "v0/rsc.zip", base + "v01/rsc.zip", base + "v1/rsc.zip.bak",
		base + "v1/other.zip", base + "v1/nested/rsc.zip", base + "v+1/rsc.zip",
		base + "v2/rsc.zip", base + "v9/rsc.zip", base + "v10/rsc.zip",
	}
	store := newFakeStore(protected...)
	store.existing[base+"v1/rsc.zip"] = struct{}{}
	p := NewPipeline(validSpec(), Paths{}, Deps{CDNStore: store}, &fakeEmitter{})
	for _, v := range []int{9, 11} {
		if err := p.pruneRsc(t.Context(), "", v); err == nil || len(store.deleted) != 0 {
			t.Fatalf("unsafe cleanup for active v%d: %v", v, store.deleted)
		}
	}
	if err := p.pruneRsc(t.Context(), "", 10); err != nil {
		t.Fatal(err)
	}
	if len(store.deleted) != 1 || store.deleted[0] != base+"v1/rsc.zip" {
		t.Fatalf("deleted %v", store.deleted)
	}
	for _, key := range protected {
		if _, ok := store.existing[key]; !ok {
			t.Errorf("removed %s", key)
		}
	}
}
