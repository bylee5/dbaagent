package pkgmgr

import (
	"bufio"
	"bytes"
	"fmt"
	"strings"
)

// repoFile is a validated rpmbuilder .repo file (auto/publish-s3.sh repo_file).
type repoFile struct {
	ID      string
	BaseURL string
	Raw     []byte
}

// allowedKeys are the only keys a fetched .repo file may set. The file comes over the network,
// so anything that could weaken verification (sslverify, gpgcheck=0, extra sections) is refused.
var allowedKeys = map[string]bool{
	"name": true, "baseurl": true, "enabled": true, "gpgcheck": true, "gpgkey": true,
	"metadata_expire": true, "repo_gpgcheck": true,
}

// parseRepoFile checks that data defines exactly the repository id, served from base, with
// package signatures checked against a key from base.
func parseRepoFile(id string, data []byte, base string) (repoFile, error) {
	base = strings.TrimRight(base, "/") + "/"
	var section string
	kv := map[string]string{}
	sc := bufio.NewScanner(bytes.NewReader(data))
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		if line[0] == '[' {
			if section != "" {
				return repoFile{}, fmt.Errorf("%s.repo: more than one section", id)
			}
			section = strings.TrimSuffix(strings.TrimPrefix(line, "["), "]")
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok || section == "" {
			return repoFile{}, fmt.Errorf("%s.repo line %d: unexpected %q", id, n, line)
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if !allowedKeys[k] {
			return repoFile{}, fmt.Errorf("%s.repo: key %q is not allowed", id, k)
		}
		kv[k] = v
	}
	switch {
	case section != id:
		return repoFile{}, fmt.Errorf("%s.repo: section is [%s], want [%s]", id, section, id)
	case !strings.HasPrefix(kv["baseurl"], base):
		return repoFile{}, fmt.Errorf("%s.repo: baseurl %q is not under %s", id, kv["baseurl"], base)
	case kv["gpgcheck"] != "1":
		return repoFile{}, fmt.Errorf("%s.repo: gpgcheck must be 1", id)
	case !strings.HasPrefix(kv["gpgkey"], base):
		return repoFile{}, fmt.Errorf("%s.repo: gpgkey %q is not under %s", id, kv["gpgkey"], base)
	case kv["repo_gpgcheck"] != "" && kv["repo_gpgcheck"] != "1":
		return repoFile{}, fmt.Errorf("%s.repo: repo_gpgcheck must be 1 when set", id)
	}
	return repoFile{ID: id, BaseURL: kv["baseurl"], Raw: data}, nil
}

// repoIDsServedFrom returns the sections of a local .repo file whose baseurl is under base.
func repoIDsServedFrom(data []byte, base string) []string {
	base = strings.TrimRight(base, "/") + "/"
	var ids []string
	var section string
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "[") {
			section = strings.TrimSuffix(strings.TrimPrefix(line, "["), "]")
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok && strings.TrimSpace(k) == "baseurl" &&
			strings.HasPrefix(strings.TrimSpace(v), base) && section != "" {
			ids = append(ids, section)
		}
	}
	return ids
}
