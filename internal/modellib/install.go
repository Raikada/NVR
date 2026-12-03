package modellib

import (
	"archive/tar"
	"archive/zip"
	"compress/bzip2"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

// Modes of what the library writes.
const (
	dirMode  = 0o750
	fileMode = 0o640
	execMode = 0o750
)

// Fixed limits of an install. They are variables only so that tests can
// shorten them.
var (
	// stallTimeout fails a download when no byte arrives for this long.
	stallTimeout = 60 * time.Second
	// maxMembers and maxUnpacked bound what an archive may hold.
	maxMembers        = 20000
	maxUnpacked int64 = 1 << 30
)

const (
	connectTimeout = 30 * time.Second
	maxRedirects   = 10
)

// newHTTPClient makes the client downloads use: proxy from the
// environment, 30 s to connect and to receive headers, at most ten
// redirects and never one from https to http, no overall time limit.
func newHTTPClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           (&net.Dialer{Timeout: connectTimeout, KeepAlive: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout:   connectTimeout,
			ResponseHeaderTimeout: connectTimeout,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          4,
			IdleConnTimeout:       60 * time.Second,
		},
		CheckRedirect: checkRedirect,
	}
}

func checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= maxRedirects {
		return fmt.Errorf("the server redirected more than %d times", maxRedirects)
	}
	if len(via) > 0 && via[len(via)-1].URL.Scheme == "https" && req.URL.Scheme != "https" {
		return errors.New("the server redirected from https to an unprotected address")
	}
	return nil
}

// hostOf names the host of a catalog URL for messages.
func hostOf(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return "the download server"
	}
	return u.Host
}

// plainNetErr drops the address from a network error. A download is
// often redirected to a signed address, and that must not reach a log
// or a reply.
func plainNetErr(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

// install downloads, checks and unpacks one entry.
func (l *Library) install(e Entry, f File, key string, j *job) error {
	work, err := os.MkdirTemp(l.tmp, e.ID+"-")
	if err != nil {
		return fmt.Errorf("a temporary folder cannot be made: %w", err)
	}
	defer os.RemoveAll(work)

	out := filepath.Join(work, "out")
	if err := os.Mkdir(out, dirMode); err != nil {
		return err
	}
	// Every download of the entry, one after the other, into the one
	// folder. Nothing gets its final name before the last of them was
	// checked, so a failure half way leaves nothing installed.
	var files int
	var size, before int64
	var with []string
	for i, part := range f.all() {
		if i > 0 {
			with = append(with, part.SHA256)
		}
		download := filepath.Join(work, fmt.Sprintf("download-%d", i))
		if err := l.download(part, download, &j.read, before); err != nil {
			return err
		}
		before += part.Size
		var n int
		var bytes int64
		switch part.Unpack {
		case UnpackNone:
			n, bytes, err = unpackNone(download, out, part)
		case UnpackZip:
			n, bytes, err = unpackZip(download, out, part)
		case UnpackTarBz2:
			n, bytes, err = unpackTarBz2(l.ctx, download, out, part)
		default:
			err = fmt.Errorf("the catalog asks for an unknown way to unpack (%q)", part.Unpack)
		}
		if err != nil {
			return fmt.Errorf("%s could not be unpacked: %w", e.Name, err)
		}
		files += n
		size += bytes
	}
	if err := l.ctx.Err(); err != nil {
		return err
	}

	man := manifest{
		ID: e.ID, Version: e.Version, SHA256: f.SHA256, With: with, Platform: key,
		InstalledAt: time.Now().UTC().Truncate(time.Second), Files: files, Bytes: size,
	}
	raw, err := json.MarshalIndent(man, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(out, manifestName), append(raw, '\n'), fileMode); err != nil {
		return err
	}
	// Onto the disk before the folder gets its final name: a manifest
	// that survives a power cut must never stand beside a file that
	// did not.
	if err := syncTree(out); err != nil {
		return fmt.Errorf("%s could not be written to disk: %w", e.Name, err)
	}

	// Into place. Held under the lock so that a listing never sees a
	// folder half moved.
	l.mu.Lock()
	defer l.mu.Unlock()
	idDir := filepath.Join(l.dir, e.ID)
	if err := os.MkdirAll(idDir, dirMode); err != nil {
		return err
	}
	final := l.versionDir(e)
	if _, statErr := os.Lstat(final); statErr == nil {
		// What is there did not count as installed. Out of the way.
		if err := os.Rename(final, filepath.Join(work, "replaced")); err != nil {
			l.dropOtherVersions(e)
			return err
		}
	}
	if err := os.Rename(out, final); err != nil {
		l.dropOtherVersions(e)
		return err
	}
	// The new name itself onto the disk.
	if err := syncPath(idDir, true); err != nil {
		l.log("model library: the folder of %s could not be flushed to disk: %v", e.ID, err)
	}
	l.dropOtherVersions(e)
	return nil
}

// syncPath flushes one file or folder to the disk. It is a variable so
// that a test can see what is flushed, and when.
var syncPath = func(path string, isDir bool) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	err = f.Sync()
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	// Some file systems cannot flush a folder. That is not a failed
	// install.
	if isDir && (errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENOTSUP)) {
		return nil
	}
	return err
}

// syncTree flushes every file under root, then every folder, root
// last. Links hold no data of their own and are skipped.
func syncTree(root string) error {
	var dirs []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		switch {
		case d.IsDir():
			dirs = append(dirs, p)
		case d.Type().IsRegular():
			return syncPath(p, false)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := syncPath(dirs[i], true); err != nil {
			return err
		}
	}
	return nil
}

// download fetches f to dst, counting bytes into read on top of the
// before bytes of the entry's earlier downloads, and checks its size
// and SHA-256.
func (l *Library) download(f File, dst string, read *atomic.Int64, before int64) error {
	host := hostOf(f.URL)
	ctx, cancel := context.WithCancel(l.ctx)
	defer cancel()

	var stalled atomic.Bool
	watchdog := time.AfterFunc(stallTimeout, func() {
		stalled.Store(true)
		cancel()
	})
	defer watchdog.Stop()
	fail := func(what string, err error) error {
		if stalled.Load() {
			return fmt.Errorf("the download from %s stopped: no data arrived for %s", host, stallTimeout)
		}
		if l.ctx.Err() != nil {
			return l.ctx.Err()
		}
		return fmt.Errorf("%s %s: %w", what, host, plainNetErr(err))
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.URL, nil)
	if err != nil {
		return fmt.Errorf("the catalog's address for %s is not usable", host)
	}
	req.Header.Set("User-Agent", l.userAgent)
	res, err := l.client.Do(req)
	if err != nil {
		return fail("could not download from", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("could not download from %s: the server answered %d", host, res.StatusCode)
	}
	if res.ContentLength >= 0 && res.ContentLength != f.Size {
		return fmt.Errorf("could not download from %s: the file there is %d bytes, not the %d expected",
			host, res.ContentLength, f.Size)
	}

	file, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fileMode)
	if err != nil {
		return err
	}
	defer file.Close()
	sum := sha256.New()
	buf := make([]byte, 128<<10)
	var total int64
	for {
		n, rerr := res.Body.Read(buf)
		if n > 0 {
			watchdog.Reset(stallTimeout)
			total += int64(n)
			if total > f.Size {
				return fmt.Errorf("could not download from %s: the file there is larger than the %d bytes expected",
					host, f.Size)
			}
			sum.Write(buf[:n])
			if _, werr := file.Write(buf[:n]); werr != nil {
				return fmt.Errorf("the download could not be written to disk: %w", werr)
			}
			read.Store(before + total)
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return fail("the download was cut off by", rerr)
		}
	}
	watchdog.Stop()
	if stalled.Load() {
		return fail("", nil)
	}
	if total != f.Size {
		return fmt.Errorf("could not download from %s: it ended after %d of %d bytes", host, total, f.Size)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("the download could not be written to disk: %w", err)
	}
	if got := hex.EncodeToString(sum.Sum(nil)); !strings.EqualFold(got, f.SHA256) {
		return fmt.Errorf("%w: what %s sent does not have the pinned checksum; nothing was installed", ErrChecksum, host)
	}
	return nil
}

// unpackNone moves the download into place under its file name.
func unpackNone(download, out string, f File) (int, int64, error) {
	name, err := plainFileName(f.As)
	if err != nil {
		return 0, 0, err
	}
	dst := filepath.Join(out, name)
	if _, err := os.Lstat(dst); err == nil {
		return 0, 0, fmt.Errorf("the catalog names the file %q twice", name)
	}
	if err := os.Rename(download, dst); err != nil {
		return 0, 0, err
	}
	if err := os.Chmod(dst, fileMode); err != nil {
		return 0, 0, err
	}
	return 1, f.Size, nil
}

// plainFileName checks that a catalog file name is one name, not a
// path.
func plainFileName(name string) (string, error) {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) || name == manifestName {
		return "", fmt.Errorf("the catalog's file name %q is not usable", name)
	}
	return name, nil
}

// unpackZip takes the one wanted member out of a zip. Nothing else in
// the archive is read.
func unpackZip(download, out string, f File) (int, int64, error) {
	name, err := plainFileName(f.As)
	if err != nil {
		return 0, 0, err
	}
	zr, err := zip.OpenReader(download)
	if err != nil {
		return 0, 0, fmt.Errorf("it is not a zip archive: %w", err)
	}
	defer zr.Close()
	for _, m := range zr.File {
		if m.Name != f.Member {
			continue
		}
		if !m.Mode().IsRegular() {
			return 0, 0, fmt.Errorf("%s is not a plain file in the archive", f.Member)
		}
		if m.UncompressedSize64 > uint64(maxUnpacked) {
			return 0, 0, fmt.Errorf("%s is larger than the %d bytes allowed", f.Member, maxUnpacked)
		}
		src, err := m.Open()
		if err != nil {
			return 0, 0, err
		}
		defer src.Close()
		n, err := writeFile(filepath.Join(out, name), src, int64(m.UncompressedSize64), m.Mode())
		if err != nil {
			return 0, 0, err
		}
		return 1, n, nil
	}
	return 0, 0, fmt.Errorf("%s is missing from the archive", f.Member)
}

// writeFile writes exactly size bytes of src to a new file at dst. The
// file is 0750 when mode marks it executable, 0640 otherwise.
func writeFile(dst string, src io.Reader, size int64, mode fs.FileMode) (int64, error) {
	perm := fs.FileMode(fileMode)
	if mode&0o111 != 0 {
		perm = execMode
	}
	file, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(file, io.LimitReader(src, size+1))
	if cerr := file.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return n, err
	}
	if n != size {
		return n, fmt.Errorf("%s is not the size the archive says", filepath.Base(dst))
	}
	// The mode asked of OpenFile is cut by the process's umask.
	if err := os.Chmod(dst, perm); err != nil {
		return n, err
	}
	return n, nil
}

// memberPath turns a tar member's name into its place under the output
// folder: "" when stripping leaves nothing. It refuses absolute names
// and names with "..".
func memberPath(name string, strip int) (string, error) {
	if strings.HasPrefix(name, "/") || strings.HasPrefix(name, `\`) || filepath.IsAbs(name) {
		return "", fmt.Errorf("the archive holds an absolute name (%q)", name)
	}
	var parts []string
	for _, p := range strings.Split(name, "/") {
		switch p {
		case "", ".":
		case "..":
			return "", fmt.Errorf("the archive holds a name that leaves its folder (%q)", name)
		default:
			parts = append(parts, p)
		}
	}
	if len(parts) <= strip {
		return "", nil
	}
	return strings.Join(parts[strip:], "/"), nil
}

// kept reports whether rel is wanted: it equals an item, or lies under
// an item ending in "/". No items keeps all.
func kept(rel string, keep []string) bool {
	if len(keep) == 0 {
		return true
	}
	for _, item := range keep {
		if rel == item {
			return true
		}
		if strings.HasSuffix(item, "/") && (strings.HasPrefix(rel, item) || rel+"/" == item) {
			return true
		}
	}
	return false
}

// noLinkAbove refuses to write at rel when one of its parent folders
// under out is a symbolic link: a member must never be written through
// a link.
func noLinkAbove(out, rel string) error {
	parts := strings.Split(rel, "/")
	cur := out
	for _, p := range parts[:len(parts)-1] {
		cur = filepath.Join(cur, p)
		st, err := os.Lstat(cur)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if st.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("the archive writes through a link (%q)", rel)
		}
		if !st.IsDir() {
			return fmt.Errorf("the archive puts a file inside a file (%q)", rel)
		}
	}
	return nil
}

// unpackTarBz2 unpacks a .tar.bz2 into out, dropping f.Strip leading
// path parts and keeping what f.Keep names.
func unpackTarBz2(ctx context.Context, download, out string, f File) (int, int64, error) {
	src, err := os.Open(download)
	if err != nil {
		return 0, 0, err
	}
	defer src.Close()
	tr := tar.NewReader(bzip2.NewReader(src))

	var members, files int
	var declared, written int64
	var links []string
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return 0, 0, fmt.Errorf("it is not a readable tar.bz2 archive: %w", err)
		}
		if err := ctx.Err(); err != nil {
			return 0, 0, err
		}
		if hdr.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		members++
		if members > maxMembers {
			return 0, 0, fmt.Errorf("the archive holds more than %d members", maxMembers)
		}
		// Every member counts, kept or not: skipping one still means
		// decompressing it.
		if hdr.Size > 0 {
			declared += hdr.Size
		}
		if hdr.Size < 0 || declared > maxUnpacked {
			return 0, 0, fmt.Errorf("the archive unpacks to more than %d bytes", maxUnpacked)
		}
		rel, err := memberPath(hdr.Name, f.Strip)
		if err != nil {
			return 0, 0, err
		}
		if rel == "" || !kept(rel, f.Keep) {
			continue
		}
		if rel == manifestName {
			return 0, 0, fmt.Errorf("the archive holds a %s of its own", manifestName)
		}
		if err := noLinkAbove(out, rel); err != nil {
			return 0, 0, err
		}
		dst := filepath.Join(out, filepath.FromSlash(rel))

		switch hdr.Typeflag {
		case tar.TypeDir:
			if st, lerr := os.Lstat(dst); lerr == nil && !st.IsDir() {
				return 0, 0, fmt.Errorf("the archive names %q twice, as a file and as a folder", rel)
			}
			if err := os.MkdirAll(dst, dirMode); err != nil {
				return 0, 0, err
			}

		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(dst), dirMode); err != nil {
				return 0, 0, err
			}
			if err := clearPlace(dst, rel); err != nil {
				return 0, 0, err
			}
			n, err := writeFile(dst, tr, hdr.Size, fs.FileMode(hdr.Mode))
			if err != nil {
				return 0, 0, err
			}
			files++
			written += n

		case tar.TypeSymlink:
			if err := checkLinkTarget(rel, hdr.Linkname); err != nil {
				return 0, 0, err
			}
			if err := os.MkdirAll(filepath.Dir(dst), dirMode); err != nil {
				return 0, 0, err
			}
			if err := clearPlace(dst, rel); err != nil {
				return 0, 0, err
			}
			if err := os.Symlink(hdr.Linkname, dst); err != nil {
				return 0, 0, err
			}
			links = append(links, dst)

		case tar.TypeLink:
			return 0, 0, fmt.Errorf("the archive holds a hard link (%q)", rel)
		case tar.TypeChar, tar.TypeBlock, tar.TypeFifo:
			return 0, 0, fmt.Errorf("the archive holds a device or pipe (%q)", rel)
		default:
			return 0, 0, fmt.Errorf("the archive holds a member of a kind the recorder does not unpack (%q)", rel)
		}
	}
	if err := linksStayInside(out, links); err != nil {
		return 0, 0, err
	}
	if err := tightenDirs(out); err != nil {
		return 0, 0, err
	}
	return files, written, nil
}

// clearPlace removes a file or link an earlier member left at dst, so
// that nothing is ever written through it. A folder there is refused.
func clearPlace(dst, rel string) error {
	st, err := os.Lstat(dst)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if st.IsDir() {
		return fmt.Errorf("the archive names %q twice, as a folder and as a file", rel)
	}
	return os.Remove(dst)
}

// checkLinkTarget refuses a symbolic link whose target, resolved from
// the link's own folder, leaves the output folder.
func checkLinkTarget(rel, target string) error {
	if target == "" || strings.HasPrefix(target, "/") || strings.HasPrefix(target, `\`) || filepath.IsAbs(target) {
		return fmt.Errorf("the archive holds a link that leaves its folder (%q -> %q)", rel, target)
	}
	resolved := path.Join(path.Dir(rel), target)
	if resolved == ".." || strings.HasPrefix(resolved, "../") {
		return fmt.Errorf("the archive holds a link that leaves its folder (%q -> %q)", rel, target)
	}
	return nil
}

// maxLinkHops bounds how many links one link may lead through.
const maxLinkHops = 40

// linksStayInside follows every link that was written, through any
// other links on the way, and refuses one that leaves out at any step.
//
// The links are followed by hand, name by name, and never by asking
// the file system where they end: the folder is unpacked in one place
// and then moved to another, so a link that climbs out and names
// something that does not exist here could name a real file there. A
// link to something that was not kept points nowhere inside out and is
// left as it is.
func linksStayInside(out string, links []string) error {
	for _, link := range links {
		rel, err := filepath.Rel(out, link)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		hops := 0
		if _, err := followInside(out, nil, rel, &hops); err != nil {
			return fmt.Errorf("the archive holds a link that %w (%q)", err, rel)
		}
	}
	return nil
}

var (
	errLinkLeaves = errors.New("leaves its folder")
	errLinkLoops  = errors.New("cannot be followed")
)

// followInside walks target, a slash-separated path, from the folder
// at out/<cur...> and returns where it ends, as the names below out.
// A ".." above out, an absolute link and a chain of more than
// maxLinkHops links are errors. A name that does not exist is taken as
// a plain name.
func followInside(out string, cur []string, target string, hops *int) ([]string, error) {
	cur = append([]string(nil), cur...)
	for _, name := range strings.Split(target, "/") {
		switch name {
		case "", ".":
			continue
		case "..":
			if len(cur) == 0 {
				return nil, errLinkLeaves
			}
			cur = cur[:len(cur)-1]
			continue
		}
		at := filepath.Join(append(append([]string{out}, cur...), name)...)
		st, err := os.Lstat(at)
		if err != nil || st.Mode()&fs.ModeSymlink == 0 {
			cur = append(cur, name)
			continue
		}
		if *hops++; *hops > maxLinkHops {
			return nil, errLinkLoops
		}
		to, err := os.Readlink(at)
		if err != nil {
			return nil, errLinkLoops
		}
		to = filepath.ToSlash(to)
		if to == "" || strings.HasPrefix(to, "/") || filepath.IsAbs(to) {
			return nil, errLinkLeaves
		}
		if cur, err = followInside(out, cur, to, hops); err != nil {
			return nil, err
		}
	}
	return cur, nil
}

// tightenDirs sets every folder under out to 0750, whatever the
// process's umask made of it.
func tightenDirs(out string) error {
	return filepath.WalkDir(out, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.Chmod(p, dirMode)
		}
		return nil
	})
}
