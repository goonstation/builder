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
	a := rscRecord("a", "abc", 1)
	padded := append(rscRecord("a", "abc", 2), 1, 2)
	binary.LittleEndian.PutUint32(padded, uint32(len(padded)-5))
	unused := []byte{2, 0, 0, 0, 0, 1, 2}
	data := bytes.Join([][]byte{a, unused, padded}, nil)
	m, err := readManifest(bytes.NewReader(data))
	if err != nil || len(m) != 1 || m["a"] != (resource{Size: 3, SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte("abc")))}) {
		t.Fatalf("manifest %v, err %v", m, err)
	}
	for i, bad := range [][]byte{nil, unused, a[:4], a[:10], a[:len(a)-1], padded[:len(padded)-1], rscRecord("", "abc", 1), append(a, rscRecord("a", "def", 1)...), {0xff, 0xff, 0xff, 0xff, 0}} {
		if _, err := readManifest(bytes.NewReader(bad)); err == nil {
			t.Errorf("accepted invalid archive %d", i)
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
		if err := p.pruneRsc(t.Context(), v); err == nil || len(store.deleted) != 0 {
			t.Fatalf("unsafe cleanup for active v%d: %v", v, store.deleted)
		}
	}
	if err := p.pruneRsc(t.Context(), 10); err != nil {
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
