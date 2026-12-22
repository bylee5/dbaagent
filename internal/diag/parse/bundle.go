package parse

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"
)

// nameRe is a capture file name: the pt-stalk prefix (local time) and a kind.
var nameRe = regexp.MustCompile(`^\d{4}(_\d\d){5}-[A-Za-z0-9_.-]{1,100}$`)

// ValidName reports whether name is a capture file name such as
// "2026_12_21_23_03_57-processlist". It has no slash, so it cannot leave a directory.
func ValidName(name string) bool { return nameRe.MatchString(name) && !strings.Contains(name, "..") }

// SplitName returns the prefix ("2026_12_21_23_03_57") and kind ("processlist") of a valid name
// (RainGauge get_type).
func SplitName(name string) (prefix, kind string, ok bool) {
	if !ValidName(name) {
		return "", "", false
	}
	return name[:19], name[20:], true
}

// PrefixTime reads the prefix as a time in loc (the server's local time, which pt-stalk used).
func PrefixTime(prefix string, loc *time.Location) (time.Time, error) {
	return time.ParseInLocation("2006_01_02_15_04_05", prefix, loc)
}

// Limits bound what ReadBundle accepts (docs/diag.md 7.3).
type Limits struct {
	MaxFiles int
	MaxFile  int64
	MaxTotal int64
}

// DefaultLimits are the controller's limits for a capture bundle.
var DefaultLimits = Limits{MaxFiles: 200, MaxFile: 512 << 20, MaxTotal: 1 << 30}

// ErrBundle marks a bundle ReadBundle refused.
var ErrBundle = errors.New("diag: bad bundle")

func bad(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrBundle, fmt.Sprintf(format, a...))
}

// ReadBundle reads a capture tar.gz and calls fn for every file, in archive order. It refuses
// anything that is not a regular file with a valid name (links, devices, paths, "..", absolute
// names), a repeated name, and archives over the limits. The root entry "./" that
// "tar -C dir ." writes is skipped, and a leading "./" on names is dropped, so RainGauge
// bundles read too. Sizes are checked against what is actually read, not only the headers.
func ReadBundle(r io.Reader, lim Limits, fn func(name string, size int64, r io.Reader) error) error {
	zr, err := gzip.NewReader(r)
	if err != nil {
		return bad("gzip: %v", err)
	}
	defer zr.Close()
	tr := tar.NewReader(zr)
	seen := map[string]bool{}
	var total int64
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return bad("tar: %v", err)
		}
		name := strings.TrimPrefix(h.Name, "./")
		if h.Typeflag == tar.TypeDir && (name == "" || name == ".") {
			continue
		}
		if h.Typeflag != tar.TypeReg {
			return bad("%q is not a regular file", h.Name)
		}
		if !ValidName(name) {
			return bad("bad file name %q", h.Name)
		}
		if seen[name] {
			return bad("%q appears twice", name)
		}
		seen[name] = true
		if len(seen) > lim.MaxFiles {
			return bad("more than %d files", lim.MaxFiles)
		}
		if h.Size < 0 || h.Size > lim.MaxFile {
			return bad("%q is larger than %d bytes", name, lim.MaxFile)
		}
		if total+h.Size > lim.MaxTotal {
			return bad("larger than %d bytes in all", lim.MaxTotal)
		}
		cr := &countReader{r: io.LimitReader(tr, h.Size)}
		if err := fn(name, h.Size, cr); err != nil {
			return err
		}
		if _, err := io.Copy(io.Discard, cr); err != nil {
			return bad("%q: %v", name, err)
		}
		if cr.n != h.Size {
			return bad("%q is truncated", name)
		}
		total += cr.n
	}
	if _, err := io.Copy(io.Discard, zr); err != nil {
		return bad("gzip: %v", err)
	}
	return nil
}

type countReader struct {
	r io.Reader
	n int64
}

func (c *countReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}
