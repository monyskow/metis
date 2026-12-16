// Package extension downloads DuckDB extensions from DuckDB's core and
// community repositories into a folder in the layout LOAD searches,
// <dir>/<duckdb version>/<platform>/, for metis ext add. It writes the
// .info file INSTALL would write next to each, which a community
// extension needs to load with signature checks on.
package extension

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// Repository is one of DuckDB's built-in extension repositories.
type Repository struct {
	Name string // as INSTALL writes it into the .info file
	URL  string // the base URL INSTALL records in the .info file

	// kind is field 105 of the .info file. INSTALL leaves it out for core
	// (DuckDB does not write a field that holds its default) and writes 1
	// for community.
	kind uint64
}

// The repositories Add takes extensions from, in the order it tries them.
// Any other repository is out of reach on purpose: the engines run with
// allow_extension_repositories = 'forbidden' in serve, and only DuckDB's
// keys check the signatures.
var (
	Core      = Repository{Name: "core", URL: "http://extensions.duckdb.org"}
	Community = Repository{Name: "community", URL: "http://community-extensions.duckdb.org", kind: 1}
)

// Repositories lists Core and Community, in the order Add tries them.
var Repositories = []Repository{Core, Community}

// FileURL returns the URL of name's gzipped file for a DuckDB version and
// platform, as INSTALL records it in the .info file.
func (r Repository) FileURL(version, platform, name string) string {
	return r.URL + "/" + version + "/" + platform + "/" + name + ".duckdb_extension.gz"
}

// downloadURL is FileURL over HTTPS. Both hosts serve the same files
// there, and Go, unlike DuckDB without httpfs, can use it.
func (r Repository) downloadURL(version, platform, name string) string {
	return "https" + strings.TrimPrefix(r.FileURL(version, platform, name), "http")
}

// ErrNotFound means neither repository has the extension for the DuckDB
// version and platform: the name is wrong, or the extension is not built
// for them.
var ErrNotFound = errors.New("extension not found")

// ErrInUse means a running engine, such as metis serve, has the extension
// loaded, so Add left the old copy as it was. It happens on Windows only.
var ErrInUse = errors.New("a running metis has it loaded")

// errMissing is a 404 from one repository; Add then tries the next.
var errMissing = errors.New("missing in this repository")

// Request says what Add downloads and where.
type Request struct {
	Name     string // extension name, as in LOAD
	Version  string // DuckDB version of the bundled engine, for example v2.0.1
	Platform string // DuckDB platform of the bundled engine, for example osx_arm64
	Dir      string // the extensions folder; files go to Dir/Version/Platform/

	// Client does the downloads; nil means http.DefaultClient.
	Client *http.Client
}

// Result is what Add installed.
type Result struct {
	Path       string // the .duckdb_extension file
	Repository Repository
	Metadata   Metadata
}

// Add downloads req.Name from the core repository or, when core does not
// have it, the community one, checks that it is built for req.Version and
// req.Platform, and puts it with its .info file into
// req.Dir/req.Version/req.Platform/, replacing an older copy. A failed
// download or check leaves the folder as it was. Errors wrap ErrNotFound
// when neither repository has the file, and ErrInUse when a running
// engine has the older copy loaded (Windows only), which then stays.
func Add(ctx context.Context, req Request) (Result, error) {
	folder := filepath.Join(req.Dir, req.Version, req.Platform)
	for _, repo := range Repositories {
		tmp, err := download(ctx, req, repo, folder)
		if errors.Is(err, errMissing) {
			continue
		}
		if err != nil {
			return Result{}, err
		}
		res, err := install(tmp, req, repo, folder)
		if err != nil {
			return Result{}, errors.Join(err, removeIfExists(tmp))
		}
		return res, nil
	}
	return Result{}, fmt.Errorf("%w: neither DuckDB's core nor its community repository has %q for DuckDB %s on %s",
		ErrNotFound, req.Name, req.Version, req.Platform)
}

// download fetches repo's file for req and unpacks it into a temporary
// file in folder, which it creates. It returns errMissing for a 404.
func download(ctx context.Context, req Request, repo Repository, folder string) (string, error) {
	url := repo.downloadURL(req.Version, req.Platform, req.Name)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", fmt.Errorf("download %s: %w", url, err)
	}
	client := req.Client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("download %s: %w", url, ctx.Err())
		}
		return "", fmt.Errorf("cannot download %s, check the network connection: %w", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return "", errMissing
	case resp.StatusCode != http.StatusOK:
		return "", fmt.Errorf("download %s: %s", url, resp.Status)
	}
	if err := os.MkdirAll(folder, 0o755); err != nil {
		return "", fmt.Errorf("create %s: %w", folder, err)
	}
	tmp, err := unpack(resp.Body, folder, req.Name)
	if err != nil {
		return "", fmt.Errorf("download %s: %w", url, err)
	}
	return tmp, nil
}

// unpack gunzips r into a new temporary file in folder and returns its
// path. The name does not end in .duckdb_extension, so neither LOAD nor
// metis doctor sees a half-written file.
func unpack(r io.Reader, folder, name string) (string, error) {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return "", fmt.Errorf("not a gzip file: %w", err)
	}
	f, err := os.CreateTemp(folder, name+".*.tmp")
	if err != nil {
		return "", err
	}
	_, copyErr := io.Copy(f, gz)
	closeErr := f.Close()
	if err := errors.Join(copyErr, closeErr); err != nil {
		return "", errors.Join(err, removeIfExists(f.Name()))
	}
	return f.Name(), nil
}

// install checks the unpacked file tmp and moves it, with its .info file,
// to the name LOAD looks for.
func install(tmp string, req Request, repo Repository, folder string) (Result, error) {
	meta, err := ReadMetadataFile(tmp)
	if err != nil {
		return Result{}, err
	}
	if err := meta.Check(req.Version, req.Platform); err != nil {
		return Result{}, fmt.Errorf("%s from %s: %w", req.Name, repo.Name, err)
	}
	path := filepath.Join(folder, req.Name+".duckdb_extension")
	info := Info(repo, req.Version, req.Platform, req.Name, meta.ExtensionVersion)
	infoTmp, err := writeTemp(path+".info", info)
	if err != nil {
		return Result{}, err
	}
	if err := errors.Join(publicFile(tmp), publicFile(infoTmp)); err != nil {
		return Result{}, errors.Join(err, removeIfExists(infoTmp))
	}
	if err := swapIn(tmp, infoTmp, path); err != nil {
		return Result{}, errors.Join(err, removeIfExists(infoTmp))
	}
	return Result{Path: path, Repository: repo, Metadata: meta}, nil
}

// publicFile makes a file from os.CreateTemp (mode 0600) readable for
// everyone, as INSTALL leaves it: metis serve or a scheduled metis run
// may run under another account than the one that ran ext add.
func publicFile(path string) error {
	if err := os.Chmod(path, 0o644); err != nil {
		return fmt.Errorf("install %s: %w", path, err)
	}
	return nil
}

// swapIn moves the new extension tmp and its .info infoTmp to path and
// path.info. The old extension is moved aside first and put back when a
// later step fails, so the folder then holds the old pair: an old
// extension next to a new .info would fail LOAD on the version.
//
// On Windows a running engine that has the old file loaded does not stop
// the move aside (a loaded DLL can be renamed), only its removal at the
// end. So the moved-aside file is checked first, and when it is loaded it
// goes back under its name and swapIn fails with ErrInUse. Checking after
// the move means no new LOAD can pick up the old file in between. On
// macOS and Linux a loaded file never counts as in use: the running
// engine keeps the old inode and the removal succeeds.
func swapIn(tmp, infoTmp, path string) error {
	backup := path + ".old"
	hadOld, err := moveAside(path, backup)
	if err != nil {
		return err
	}
	restore := func(cause error) error {
		if !hadOld {
			return cause
		}
		return errors.Join(cause, os.Rename(backup, path))
	}
	if hadOld {
		if err := refuseInUse(backup, path); err != nil {
			return restore(err)
		}
	}
	if err := os.Rename(tmp, path); err != nil {
		return restore(fmt.Errorf("install %s: %w", path, err))
	}
	if err := os.Rename(infoTmp, path+".info"); err != nil {
		return restore(fmt.Errorf("install %s.info: %w", path, errors.Join(err, os.Rename(path, tmp))))
	}
	if !hadOld {
		return nil
	}
	if err := os.Remove(backup); err != nil {
		return fmt.Errorf("installed %s, but the old copy %s is left: %w", path, backup, err)
	}
	return nil
}

// refuseInUse returns an error wrapping ErrInUse when backup, the old
// extension moved aside from path, is loaded by a running engine.
func refuseInUse(backup, path string) error {
	loaded, err := inUse(backup)
	if err != nil {
		return fmt.Errorf("replace %s: %w", path, err)
	}
	if loaded {
		return fmt.Errorf("cannot replace %s: %w; stop metis serve (or any running metis that loaded it) and run metis ext add again",
			path, ErrInUse)
	}
	return nil
}

// moveAside renames path to backup and reports whether path existed.
func moveAside(path, backup string) (bool, error) {
	err := os.Rename(path, backup)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("replace %s: %w", path, err)
	}
	return true, nil
}

// writeTemp writes b to a new temporary file next to path and returns its
// name, which does not end in .info, so LOAD never reads it.
func writeTemp(path string, b []byte) (string, error) {
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return "", fmt.Errorf("write %s: %w", path, err)
	}
	_, writeErr := f.Write(b)
	closeErr := f.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		return "", fmt.Errorf("write %s: %w", path, errors.Join(err, removeIfExists(f.Name())))
	}
	return f.Name(), nil
}

// removeIfExists removes a temporary file; one already gone is fine.
func removeIfExists(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Metadata is what DuckDB reads from the end of an extension file before
// it loads it.
type Metadata struct {
	ABI              string // CPP, or C_STRUCT for an extension built on DuckDB's C API
	ExtensionVersion string // what INSTALL writes as the version into the .info file
	DuckDBVersion    string // CPP only: the DuckDB version it is built for
	CAPIVersion      string // C API only: the lowest C API version it needs
	Platform         string
}

// The metadata is 8 fields of 32 bytes, NUL padded, just before the
// 256-byte signature at the end of the file.
const (
	fieldSize     = 32
	metadataSize  = 8 * fieldSize
	signatureSize = 256
	trailerSize   = metadataSize + signatureSize
	magicValue    = "4"
)

// ReadMetadataFile reads the metadata of the extension file at path.
func ReadMetadataFile(path string) (Metadata, error) {
	f, err := os.Open(path)
	if err != nil {
		return Metadata{}, err
	}
	defer func() { _ = f.Close() }() // read only: nothing to lose
	st, err := f.Stat()
	if err != nil {
		return Metadata{}, err
	}
	if st.Size() < trailerSize {
		return Metadata{}, fmt.Errorf("%s is not a DuckDB extension: only %d bytes", path, st.Size())
	}
	trailer := make([]byte, trailerSize)
	if _, err := f.ReadAt(trailer, st.Size()-trailerSize); err != nil {
		return Metadata{}, fmt.Errorf("read %s: %w", path, err)
	}
	meta, err := ParseMetadata(trailer)
	if err != nil {
		return Metadata{}, fmt.Errorf("%s: %w", path, err)
	}
	return meta, nil
}

// ParseMetadata reads the metadata from the last 512 bytes of an
// extension file. Field 3 is the ABI, 4 the extension version, 6 the
// platform and 7 a magic value. Field 5 depends on the ABI: the DuckDB
// version for CPP, the lowest C API version for C_STRUCT (such as h3), so
// a C API extension built for DuckDB v2.0.1 may say v1.2.0 there.
func ParseMetadata(trailer []byte) (Metadata, error) {
	if len(trailer) != trailerSize {
		return Metadata{}, fmt.Errorf("metadata: got %d bytes, want %d", len(trailer), trailerSize)
	}
	field := func(i int) string {
		return string(bytes.TrimRight(trailer[i*fieldSize:(i+1)*fieldSize], "\x00"))
	}
	if field(7) != magicValue {
		return Metadata{}, errors.New("not a DuckDB extension: no metadata before the signature")
	}
	meta := Metadata{ABI: field(3), ExtensionVersion: field(4), Platform: field(6)}
	if meta.ABI == "CPP" {
		meta.DuckDBVersion = field(5)
	} else {
		meta.CAPIVersion = field(5)
	}
	return meta, nil
}

// Check reports whether the extension is built for the DuckDB version and
// platform. A C API extension names no DuckDB version; its C API version
// is left to LOAD.
func (m Metadata) Check(version, platform string) error {
	if m.Platform != platform {
		return fmt.Errorf("built for platform %q, want %q", m.Platform, platform)
	}
	if m.ABI == "CPP" && m.DuckDBVersion != version {
		return fmt.Errorf("built for DuckDB %q, want %q", m.DuckDBVersion, version)
	}
	if m.ExtensionVersion == "" {
		return errors.New("no extension version in its metadata")
	}
	return nil
}

// Field ids of the .info file, from DuckDB's ExtensionInstallInfo.
const (
	infoMode          = 100 // 1: installed from a repository
	infoFullPath      = 101 // the URL of the file
	infoRepositoryURL = 102
	infoVersion       = 103 // must match the extension's metadata
	infoKind          = 105 // see Repository.kind
	infoRepository    = 106
)

// Info returns the <name>.duckdb_extension.info file INSTALL writes for
// an extension from repo, as of DuckDB 2.0.1. It is DuckDB's binary
// serialization: per field a little-endian 16-bit id and the value, a
// LEB128 number or a LEB128 length and the text, then 0xFFFF. It leaves
// out the HTTP etag (104) and the signing key's fingerprint (107), which
// LOAD does not check, as scripts/lib/duckdb.sh does for the shipped
// mssql.
func Info(repo Repository, version, platform, name, extensionVersion string) []byte {
	var b []byte
	b = appendNumber(b, infoMode, 1)
	b = appendText(b, infoFullPath, repo.FileURL(version, platform, name))
	b = appendText(b, infoRepositoryURL, repo.URL)
	b = appendText(b, infoVersion, extensionVersion)
	if repo.kind != 0 {
		b = appendNumber(b, infoKind, repo.kind)
	}
	b = appendText(b, infoRepository, repo.Name)
	return append(b, 0xff, 0xff)
}

func appendNumber(b []byte, id uint16, n uint64) []byte {
	b = binary.LittleEndian.AppendUint16(b, id)
	return binary.AppendUvarint(b, n)
}

func appendText(b []byte, id uint16, s string) []byte {
	b = binary.LittleEndian.AppendUint16(b, id)
	b = binary.AppendUvarint(b, uint64(len(s)))
	return append(b, s...)
}
