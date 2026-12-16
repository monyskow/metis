package extension

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestFileURL(t *testing.T) {
	for _, tc := range []struct {
		repo             Repository
		name, url, dlURL string
	}{
		{Core, "fts", "http://extensions.duckdb.org/v2.0.1/osx_arm64/fts.duckdb_extension.gz",
			"https://extensions.duckdb.org/v2.0.1/osx_arm64/fts.duckdb_extension.gz"},
		{Community, "h3", "http://community-extensions.duckdb.org/v2.0.1/osx_arm64/h3.duckdb_extension.gz",
			"https://community-extensions.duckdb.org/v2.0.1/osx_arm64/h3.duckdb_extension.gz"},
	} {
		if got := tc.repo.FileURL("v2.0.1", "osx_arm64", tc.name); got != tc.url {
			t.Errorf("FileURL %s = %s, want %s", tc.name, got, tc.url)
		}
		if got := tc.repo.downloadURL("v2.0.1", "osx_arm64", tc.name); got != tc.dlURL {
			t.Errorf("downloadURL %s = %s, want %s", tc.name, got, tc.dlURL)
		}
	}
}

// trailer builds the last 512 bytes of an extension file with the given
// metadata fields 3 to 6 and a zero signature.
func trailer(abi, field4, field5, platform string) []byte {
	b := make([]byte, trailerSize)
	for i, v := range map[int]string{3: abi, 4: field4, 5: field5, 6: platform, 7: magicValue} {
		copy(b[i*fieldSize:], v)
	}
	return b
}

// The fields as they are in fts (CPP) and h3 (C API) for v2.0.1 on
// osx_arm64, read from the files INSTALL downloaded.
func TestParseMetadata(t *testing.T) {
	for _, tc := range []struct {
		name    string
		trailer []byte
		want    Metadata
	}{
		{"fts", trailer("CPP", "623ee80e0b", "v2.0.1", "osx_arm64"),
			Metadata{ABI: "CPP", ExtensionVersion: "623ee80e0b", DuckDBVersion: "v2.0.1", Platform: "osx_arm64"}},
		{"h3", trailer("C_STRUCT", "v2.0.1", "v1.2.0", "osx_arm64"),
			Metadata{ABI: "C_STRUCT", ExtensionVersion: "v2.0.1", CAPIVersion: "v1.2.0", Platform: "osx_arm64"}},
	} {
		got, err := ParseMetadata(tc.trailer)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got != tc.want {
			t.Errorf("%s: %+v, want %+v", tc.name, got, tc.want)
		}
		if err := got.Check("v2.0.1", "osx_arm64"); err != nil {
			t.Errorf("%s: Check: %v", tc.name, err)
		}
	}
	if _, err := ParseMetadata(make([]byte, trailerSize)); err == nil {
		t.Error("a file without metadata parsed")
	}
}

func TestMetadataCheck(t *testing.T) {
	for _, tc := range []struct {
		name string
		meta Metadata
		want string
	}{
		{"other platform", Metadata{ABI: "CPP", ExtensionVersion: "x", DuckDBVersion: "v2.0.1", Platform: "linux_amd64"}, `platform "linux_amd64"`},
		{"other DuckDB", Metadata{ABI: "CPP", ExtensionVersion: "x", DuckDBVersion: "v1.5.6", Platform: "osx_arm64"}, `DuckDB "v1.5.6"`},
		{"C API other platform", Metadata{ABI: "C_STRUCT", ExtensionVersion: "x", CAPIVersion: "v1.2.0", Platform: "windows_amd64"}, `platform "windows_amd64"`},
		{"no version", Metadata{ABI: "CPP", DuckDBVersion: "v2.0.1", Platform: "osx_arm64"}, "no extension version"},
	} {
		err := tc.meta.Check("v2.0.1", "osx_arm64")
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want an error with %q", tc.name, err, tc.want)
		}
	}
}

// The .info files INSTALL wrote on DuckDB 2.0.1 osx_arm64 for fts (core)
// and h3 (community), without the etag (104) and key fingerprint (107)
// fields, which Info leaves out.
func TestInfoMatchesInstall(t *testing.T) {
	text := func(id uint16, s string) []byte {
		return append([]byte{byte(id), byte(id >> 8), byte(len(s))}, s...)
	}
	number := func(id uint16, n byte) []byte { return []byte{byte(id), byte(id >> 8), n} }
	join := func(parts ...[]byte) []byte { return append(bytes.Join(parts, nil), 0xff, 0xff) }

	fts := join(number(100, 1),
		text(101, "http://extensions.duckdb.org/v2.0.1/osx_arm64/fts.duckdb_extension.gz"),
		text(102, "http://extensions.duckdb.org"),
		text(103, "623ee80e0b"),
		text(106, "core"))
	if got := Info(Core, "v2.0.1", "osx_arm64", "fts", "623ee80e0b"); !bytes.Equal(got, fts) {
		t.Errorf("fts:\n got %q\nwant %q", got, fts)
	}
	h3 := join(number(100, 1),
		text(101, "http://community-extensions.duckdb.org/v2.0.1/osx_arm64/h3.duckdb_extension.gz"),
		text(102, "http://community-extensions.duckdb.org"),
		text(103, "v2.0.1"),
		number(105, 1),
		text(106, "community"))
	if got := Info(Community, "v2.0.1", "osx_arm64", "h3", "v2.0.1"); !bytes.Equal(got, h3) {
		t.Errorf("h3:\n got %q\nwant %q", got, h3)
	}
}

// A text of 128 bytes or more needs a two-byte LEB128 length.
func TestInfoLongText(t *testing.T) {
	name := strings.Repeat("a", 100)
	b := Info(Community, "v2.0.1", "osx_arm64", name, "v1")
	url := Community.FileURL("v2.0.1", "osx_arm64", name)
	head := binary.AppendUvarint([]byte{101, 0}, uint64(len(url)))
	if len(url) < 128 || !bytes.Contains(b, append(head, url...)) {
		t.Errorf("%q has no field 101 with %d-byte %s", b, len(url), url)
	}
}

// fakeRepos serves files for the hosts of Core and Community from a test
// server, by host and path, and 404 for anything else.
func fakeRepos(t *testing.T, files map[string][]byte) *http.Client {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, ok := files[r.Host+r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		var gz bytes.Buffer
		zw := gzip.NewWriter(&gz)
		if _, err := zw.Write(b); err != nil {
			t.Error(err)
		}
		if err := zw.Close(); err != nil {
			t.Error(err)
		}
		_, _ = w.Write(gz.Bytes())
	}))
	t.Cleanup(srv.Close)
	target, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Client{Transport: redirect{target}}
}

// redirect sends every request to target, keeping the Host header.
type redirect struct{ target *url.URL }

func (r redirect) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.URL.Scheme, req.URL.Host = r.target.Scheme, r.target.Host
	return http.DefaultTransport.RoundTrip(req)
}

// fakeExtension is a file with the metadata trailer of an extension.
func fakeExtension(abi, field4, field5, platform string) []byte {
	return append([]byte("code"), trailer(abi, field4, field5, platform)...)
}

func request(t *testing.T, client *http.Client, name string) Request {
	return Request{Name: name, Version: "v2.0.1", Platform: "osx_arm64", Dir: t.TempDir(), Client: client}
}

// folderNames lists the folder LOAD searches, or nil when it is missing.
func folderNames(t *testing.T, req Request) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(req.Dir, req.Version, req.Platform))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestAddCoreFirstThenCommunity(t *testing.T) {
	fts := fakeExtension("CPP", "623ee80e0b", "v2.0.1", "osx_arm64")
	h3 := fakeExtension("C_STRUCT", "v2.0.1", "v1.2.0", "osx_arm64")
	client := fakeRepos(t, map[string][]byte{
		"extensions.duckdb.org/v2.0.1/osx_arm64/fts.duckdb_extension.gz":           fts,
		"community-extensions.duckdb.org/v2.0.1/osx_arm64/fts.duckdb_extension.gz": []byte("not this one"),
		"community-extensions.duckdb.org/v2.0.1/osx_arm64/h3.duckdb_extension.gz":  h3,
	})
	for _, tc := range []struct {
		name    string
		content []byte
		repo    Repository
		version string
	}{
		{"fts", fts, Core, "623ee80e0b"},
		{"h3", h3, Community, "v2.0.1"},
	} {
		req := request(t, client, tc.name)
		res, err := Add(context.Background(), req)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		want := filepath.Join(req.Dir, "v2.0.1", "osx_arm64", tc.name+".duckdb_extension")
		if res.Path != want || res.Repository != tc.repo {
			t.Errorf("%s: %s from %s, want %s from %s", tc.name, res.Path, res.Repository.Name, want, tc.repo.Name)
		}
		if got, err := os.ReadFile(want); err != nil || !bytes.Equal(got, tc.content) {
			t.Errorf("%s: file %q, %v", tc.name, got, err)
		}
		info := Info(tc.repo, "v2.0.1", "osx_arm64", tc.name, tc.version)
		if got, err := os.ReadFile(want + ".info"); err != nil || !bytes.Equal(got, info) {
			t.Errorf("%s: .info %q, %v; want %q", tc.name, got, err, info)
		}
		if names := folderNames(t, req); len(names) != 2 {
			t.Errorf("%s: folder holds %v, want the extension and its .info", tc.name, names)
		}
	}
}

// A name neither repository has fails with ErrNotFound and creates no
// folder.
func TestAddUnknownName(t *testing.T) {
	req := request(t, fakeRepos(t, nil), "nosuch")
	_, err := Add(context.Background(), req)
	if !errors.Is(err, ErrNotFound) || !strings.Contains(err.Error(), `"nosuch" for DuckDB v2.0.1 on osx_arm64`) {
		t.Errorf("error %v, want ErrNotFound naming the name, version and platform", err)
	}
	if _, err := os.Stat(filepath.Join(req.Dir, "v2.0.1")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("folder created: %v", err)
	}
}

// A file built for another platform or DuckDB version is refused and
// leaves nothing behind, also not over an older copy.
func TestAddWrongBuild(t *testing.T) {
	client := fakeRepos(t, map[string][]byte{
		"extensions.duckdb.org/v2.0.1/osx_arm64/plat.duckdb_extension.gz": fakeExtension("CPP", "1", "v2.0.1", "linux_amd64"),
		"extensions.duckdb.org/v2.0.1/osx_arm64/ver.duckdb_extension.gz":  fakeExtension("CPP", "1", "v1.5.6", "osx_arm64"),
		"extensions.duckdb.org/v2.0.1/osx_arm64/junk.duckdb_extension.gz": []byte("<html>not an extension</html>"),
	})
	for name, want := range map[string]string{
		"plat": `built for platform "linux_amd64", want "osx_arm64"`,
		"ver":  `built for DuckDB "v1.5.6", want "v2.0.1"`,
		"junk": "not a DuckDB extension",
	} {
		req := request(t, client, name)
		old := filepath.Join(req.Dir, "v2.0.1", "osx_arm64", name+".duckdb_extension")
		if err := os.MkdirAll(filepath.Dir(old), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(old, []byte("old"), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := Add(context.Background(), req)
		if err == nil || errors.Is(err, ErrNotFound) || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want an error with %q", name, err, want)
		}
		if names := folderNames(t, req); len(names) != 1 || names[0] != name+".duckdb_extension" {
			t.Errorf("%s: folder holds %v, want only the old file", name, names)
		}
	}
}

// Without network the error says so and is not ErrNotFound.
func TestAddNoNetwork(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := &url.URL{Scheme: "http", Host: ln.Addr().String()}
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	req := request(t, &http.Client{Transport: redirect{closed}}, "fts")
	_, err = Add(context.Background(), req)
	if err == nil || errors.Is(err, ErrNotFound) || !strings.Contains(err.Error(), "check the network connection") {
		t.Errorf("error %v, want a network error", err)
	}
	if _, err := os.Stat(filepath.Join(req.Dir, "v2.0.1")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("folder created: %v", err)
	}
}

// rawRepo serves handler for every request and returns a client that
// sends all downloads to it, whatever host they name.
func rawRepo(t *testing.T, handler http.HandlerFunc) *http.Client {
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	target, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Client{Transport: redirect{target}}
}

func gzipped(t *testing.T, b []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// writeOld puts an installed copy of name, with its .info, into req's
// folder and returns the folder.
func writeOld(t *testing.T, req Request) string {
	t.Helper()
	folder := filepath.Join(req.Dir, req.Version, req.Platform)
	if err := os.MkdirAll(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, ext := range []string{".duckdb_extension", ".duckdb_extension.info"} {
		if err := os.WriteFile(filepath.Join(folder, req.Name+ext), []byte("old"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return folder
}

// assertOldCopy fails unless the folder holds only the old extension and
// its .info: no temporary files, no half-written new copy.
func assertOldCopy(t *testing.T, req Request) {
	t.Helper()
	names := folderNames(t, req)
	want := []string{req.Name + ".duckdb_extension", req.Name + ".duckdb_extension.info"}
	if len(names) != 2 || names[0] != want[0] || names[1] != want[1] {
		t.Errorf("folder holds %v, want %v", names, want)
	}
	if b, err := os.ReadFile(filepath.Join(req.Dir, req.Version, req.Platform, want[0])); err != nil || string(b) != "old" {
		t.Errorf("old copy is %q, %v", b, err)
	}
}

// A body cut off in the middle of the gzip stream, or one that is not
// gzip at all, fails the download and leaves the old copy and no
// temporary file in the folder.
func TestAddBrokenDownloadKeepsOldCopy(t *testing.T) {
	whole := gzipped(t, bytes.Repeat([]byte("x"), 1<<20))
	for name, body := range map[string][]byte{
		"truncated": whole[:len(whole)/2],
		"not gzip":  []byte("<html>502 Bad Gateway</html>"),
		"empty":     nil,
	} {
		client := rawRepo(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(body) })
		req := request(t, client, "fts")
		writeOld(t, req)
		_, err := Add(context.Background(), req)
		if err == nil || errors.Is(err, ErrNotFound) {
			t.Errorf("%s: error %v, want a download error", name, err)
		}
		assertOldCopy(t, req)
	}
}

// A server that drops the connection after promising more bytes than it
// sends fails the download and leaves the old copy.
func TestAddConnectionDroppedKeepsOldCopy(t *testing.T) {
	whole := gzipped(t, bytes.Repeat([]byte("x"), 1<<20))
	client := rawRepo(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(whole)))
		_, _ = w.Write(whole[:len(whole)/2])
	})
	req := request(t, client, "fts")
	writeOld(t, req)
	if _, err := Add(context.Background(), req); err == nil {
		t.Error("Add succeeded on a short body")
	}
	assertOldCopy(t, req)
}

// An HTTP error other than 404 stops Add: it does not fall through to
// the community repository, and the old copy stays.
func TestAddServerError(t *testing.T) {
	var hosts []string
	client := rawRepo(t, func(w http.ResponseWriter, r *http.Request) {
		hosts = append(hosts, r.Host)
		http.Error(w, "boom", http.StatusInternalServerError)
	})
	req := request(t, client, "fts")
	writeOld(t, req)
	_, err := Add(context.Background(), req)
	if err == nil || errors.Is(err, ErrNotFound) || !strings.Contains(err.Error(), "500") {
		t.Errorf("error %v, want a 500 error", err)
	}
	if len(hosts) != 1 {
		t.Errorf("asked %v, want only core", hosts)
	}
	assertOldCopy(t, req)
}

// A wrong build over an existing copy also keeps its .info.
func TestAddWrongBuildKeepsInfo(t *testing.T) {
	client := fakeRepos(t, map[string][]byte{
		"extensions.duckdb.org/v2.0.1/osx_arm64/fts.duckdb_extension.gz": fakeExtension("CPP", "1", "v1.5.6", "osx_arm64"),
	})
	req := request(t, client, "fts")
	writeOld(t, req)
	if _, err := Add(context.Background(), req); err == nil {
		t.Fatal("Add accepted a build for another DuckDB")
	}
	assertOldCopy(t, req)
}

// A good download replaces an older copy and its .info completely.
func TestAddReplacesOldCopy(t *testing.T) {
	fts := fakeExtension("CPP", "623ee80e0b", "v2.0.1", "osx_arm64")
	client := fakeRepos(t, map[string][]byte{"extensions.duckdb.org/v2.0.1/osx_arm64/fts.duckdb_extension.gz": fts})
	req := request(t, client, "fts")
	folder := writeOld(t, req)
	if _, err := Add(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(folder, "fts.duckdb_extension")); !bytes.Equal(got, fts) {
		t.Errorf("extension not replaced: %q", got)
	}
	info := Info(Core, "v2.0.1", "osx_arm64", "fts", "623ee80e0b")
	if got, _ := os.ReadFile(filepath.Join(folder, "fts.duckdb_extension.info")); !bytes.Equal(got, info) {
		t.Errorf(".info not replaced: %q", got)
	}
	if names := folderNames(t, req); len(names) != 2 {
		t.Errorf("folder holds %v", names)
	}
}

// A server that accepts the request and never answers, or stalls in the
// body, returns promptly once the context ends, with the context error,
// and leaves the old copy.
func TestAddCancelWhileHanging(t *testing.T) {
	for _, stallBody := range []bool{false, true} {
		release := make(chan struct{})
		client := rawRepo(t, func(w http.ResponseWriter, r *http.Request) {
			if stallBody {
				w.Header().Set("Content-Length", "1000000")
				_, _ = w.Write([]byte{0x1f, 0x8b})
				w.(http.Flusher).Flush()
			}
			select {
			case <-release:
			case <-r.Context().Done():
			}
		})
		req := request(t, client, "fts")
		writeOld(t, req)
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		start := time.Now()
		_, err := Add(ctx, req)
		cancel()
		close(release)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("stallBody=%v: error %v, want the context error", stallBody, err)
		}
		if d := time.Since(start); d > 3*time.Second {
			t.Errorf("stallBody=%v: returned after %v", stallBody, d)
		}
		assertOldCopy(t, req)
	}
}

// When the .info cannot be put in place (here a folder blocks its name),
// the old extension is back and no temporary file is left.
func TestAddFailedInfoRenameRestoresOldCopy(t *testing.T) {
	fts := fakeExtension("CPP", "623ee80e0b", "v2.0.1", "osx_arm64")
	client := fakeRepos(t, map[string][]byte{"extensions.duckdb.org/v2.0.1/osx_arm64/fts.duckdb_extension.gz": fts})
	req := request(t, client, "fts")
	folder := writeOld(t, req)
	info := filepath.Join(folder, "fts.duckdb_extension.info")
	if err := os.Remove(info); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(info, "blocker"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := Add(context.Background(), req); err == nil {
		t.Fatal("Add succeeded with a folder in place of the .info")
	}
	assertOldCopy(t, req)
}

// Both files are readable for other accounts, as INSTALL leaves them:
// serve or a scheduled run may run as another user.
func TestAddFileModes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no Unix file modes on Windows")
	}
	fts := fakeExtension("CPP", "623ee80e0b", "v2.0.1", "osx_arm64")
	client := fakeRepos(t, map[string][]byte{"extensions.duckdb.org/v2.0.1/osx_arm64/fts.duckdb_extension.gz": fts})
	res, err := Add(context.Background(), request(t, client, "fts"))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{res.Path, res.Path + ".info"} {
		st, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if mode := st.Mode().Perm(); mode != 0o644 {
			t.Errorf("%s has mode %v, want 0644", path, mode)
		}
	}
}
