package mongodb

import (
	"bytes"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// serverConf holds the mongod.conf values the agent uses, with the rpmbuilder defaults.
type serverConf struct {
	DBPath    string
	LogPath   string
	Port      int
	BindIP    string
	BindIPAll bool
	ReplSet   string
	KeyFile   string
	Auth      bool
}

func parseConf(b []byte) (serverConf, error) {
	var m map[string]any
	if err := yaml.Unmarshal(b, &m); err != nil {
		return serverConf{}, fmt.Errorf("mongod.conf: %w", err)
	}
	c := serverConf{DBPath: "/data/db", Port: 27017, BindIP: "127.0.0.1"}
	str := func(key string, dst *string) {
		if v, ok := lookup(m, key); ok && v != nil {
			*dst = fmt.Sprint(v)
		}
	}
	str("storage.dbPath", &c.DBPath)
	str("systemLog.path", &c.LogPath)
	str("net.bindIp", &c.BindIP)
	str("replication.replSetName", &c.ReplSet)
	str("security.keyFile", &c.KeyFile)
	if v, ok := lookup(m, "net.port"); ok {
		p, err := strconv.Atoi(fmt.Sprint(v))
		if err != nil {
			return c, fmt.Errorf("mongod.conf net.port %v: %w", v, err)
		}
		c.Port = p
	}
	if v, ok := lookup(m, "net.bindIpAll"); ok {
		c.BindIPAll = fmt.Sprint(v) == "true"
	}
	var auth string
	str("security.authorization", &auth)
	c.Auth = auth == "enabled" || c.KeyFile != "" // keyFile implies authorization
	return c, nil
}

func lookup(m map[string]any, key string) (any, bool) {
	parts := strings.Split(key, ".")
	var cur any = m
	for _, p := range parts {
		mm, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		if cur, ok = mm[p]; !ok {
			return nil, false
		}
	}
	return cur, true
}

var confKeyRE = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]*(\.[A-Za-z][A-Za-z0-9]*)*$`)

// EditConf sets dotted keys in mongod.conf, keeping its comments; missing sections are added.
// note is written as a comment next to every value it sets.
func EditConf(text string, set map[string]string, note string) (string, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(text), &doc); err != nil {
		return "", fmt.Errorf("mongod.conf: %w", err)
	}
	if doc.Kind == 0 {
		doc = yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode}}}
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return "", errors.New("mongod.conf is not a YAML mapping")
	}
	keys := make([]string, 0, len(set))
	for k := range set {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if !confKeyRE.MatchString(k) {
			return "", fmt.Errorf("setting %q: want a dotted mongod.conf key such as net.bindIp", k)
		}
		if strings.ContainsAny(set[k], "\n\r") {
			return "", fmt.Errorf("setting %s: one line only", k)
		}
		node := doc.Content[0]
		parts := strings.Split(k, ".")
		for i, p := range parts {
			last := i == len(parts)-1
			var val *yaml.Node
			for j := 0; j+1 < len(node.Content); j += 2 {
				if node.Content[j].Value == p {
					val = node.Content[j+1]
					break
				}
			}
			if val == nil {
				val = &yaml.Node{Kind: yaml.MappingNode}
				if last {
					val = &yaml.Node{Kind: yaml.ScalarNode}
				}
				node.Content = append(node.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: p}, val)
			}
			if last {
				if val.Kind != yaml.ScalarNode {
					return "", fmt.Errorf("setting %s: mongod.conf has a section there, not a value", k)
				}
				val.Value, val.Tag, val.Style = set[k], "", 0
				if note != "" {
					val.LineComment = "# " + note
				}
			} else if val.Kind != yaml.MappingNode {
				return "", fmt.Errorf("setting %s: %s is not a section in mongod.conf", k, p)
			}
			node = val
		}
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		return "", err
	}
	_ = enc.Close()
	return buf.String(), nil
}
