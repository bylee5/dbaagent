package mongodb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/user"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/api"
)

// Member add (docs/ha.md 6.2): rs_join on the new server takes the replica set's keyFile and
// the agent's passwords and waits with an empty data directory; rs_member_add on the primary
// adds it without a vote, waits for the initial sync, then gives it a vote when that keeps the
// number of voting members odd.

// Opener decrypts a secret sealed to the agent's job key.
type Opener interface {
	Open(armored string) ([]byte, error)
}

// codeInvalidReplicaSetConfig is the error of a member removed from its replica set.
const codeInvalidReplicaSetConfig = 93

// joiningTag marks a member rs_member_add added and has not given a vote yet.
const joiningTag = "dba_agent"

var (
	joinPassword = regexp.MustCompile(`^[A-Za-z0-9]{24,64}$`)
	memberHost   = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]{0,252}[A-Za-z0-9])?:[0-9]{1,5}$`)
)

// RSJoin prepares this server to join a replica set.
type RSJoin struct {
	*Engine
	Key Opener
	Now func() time.Time
}

func (h RSJoin) parse(j api.Job) (api.RSJoinParams, api.RSJoinSecrets, error) {
	var p api.RSJoinParams
	var s api.RSJoinSecrets
	if err := json.Unmarshal(j.Params, &p); err != nil {
		return p, s, fmt.Errorf("params: %w", err)
	}
	if p.Engine != api.EngineMongoDB {
		return p, s, fmt.Errorf("engine %q: rs_join is for mongodb", p.Engine)
	}
	if p.SetName == "" {
		return p, s, errors.New("set_name is empty")
	}
	if h.Key == nil {
		return p, s, errors.New("this agent has no job key")
	}
	b, err := h.Key.Open(p.Secrets)
	if err != nil {
		return p, s, fmt.Errorf("secrets: %w", err)
	}
	if err := json.Unmarshal(b, &s); err != nil {
		return p, s, fmt.Errorf("secrets: %w", err)
	}
	if len(s.KeyFile) < 6 || len(s.KeyFile) > 1024 {
		return p, s, errors.New("secrets: the keyFile is not 6 to 1024 characters")
	}
	for _, u := range agentUsers {
		if !joinPassword.MatchString(s.Passwords[u.name]) {
			return p, s, fmt.Errorf("secrets: no usable password for %s", u.name)
		}
	}
	return p, s, nil
}

func (h RSJoin) Precheck(ctx context.Context, j api.Job, prog jobrunner.Progress) error {
	p, _, err := h.parse(j)
	if err != nil {
		return err
	}
	if !h.Managed() {
		return errors.New("MongoDB is not managed by the agent on this host")
	}
	c, err := h.conf()
	if err != nil {
		return err
	}
	if c.ReplSet != p.SetName {
		return fmt.Errorf("this server's replica set is %q, the primary's is %q", c.ReplSet, p.SetName)
	}
	cl, _, err := h.admin()
	if err != nil {
		return err
	}
	defer cl.Disconnect(context.WithoutCancel(ctx))
	var st rsStatus
	err = run(ctx, cl, "admin", bson.D{{Key: "replSetGetStatus", Value: 1}}, &st)
	var ce mongo.CommandError
	if errors.As(err, &ce) && ce.Code == codeInvalidReplicaSetConfig {
		// removed from a replica set of the same name (docs/ha.md 7.3): it refuses reads, and
		// its data is a copy of the set's, moved aside by Run, not deleted
		prog("this server was removed from replica set "+p.SetName+": it joins again with its data directory moved aside", 0.1)
		return nil
	}
	if err != nil {
		return err
	}
	if len(st.Members) != 1 {
		return fmt.Errorf("this server is already in a replica set with %d members", len(st.Members))
	}
	var dbs struct {
		Databases []struct {
			Name string `bson:"name"`
		} `bson:"databases"`
	}
	if err := run(ctx, cl, "admin", bson.D{{Key: "listDatabases", Value: 1}, {Key: "nameOnly", Value: true}}, &dbs); err != nil {
		return err
	}
	var app []string
	for _, d := range dbs.Databases {
		if !systemDBs[d.Name] {
			app = append(app, d.Name)
		}
	}
	if len(app) > 0 {
		return fmt.Errorf("this server has application databases (%s): a new member starts empty", strings.Join(app, ", "))
	}
	return nil
}

func (h RSJoin) Run(ctx context.Context, j api.Job, prog jobrunner.Progress) (json.RawMessage, error) {
	_, s, err := h.parse(j)
	if err != nil {
		return nil, err
	}
	unlock, err := h.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	c, err := h.conf()
	if err != nil {
		return nil, err
	}
	member, err := h.member()
	if err != nil {
		return nil, err
	}
	res := api.RSJoinResult{Member: member + ":" + strconv.Itoa(c.Port)}

	// escrow first (DESIGN 3.5.1): the replica set's values replace this server's
	prog("escrowing the replica set's keyFile and account passwords", 0.1)
	if _, err := h.Escrow.PutSecret(ctx, keyfileSecret, s.KeyFile); err != nil {
		return nil, fmt.Errorf("escrow %s (nothing was changed): %w", keyfileSecret, err)
	}
	for _, u := range agentUsers {
		if _, err := h.Escrow.PutSecret(ctx, SecretName(u.name), s.Passwords[u.name]); err != nil {
			return nil, fmt.Errorf("escrow %s: %w", SecretName(u.name), err)
		}
	}

	prog("stopping mongod and moving the data directory aside", 0.3)
	if err := h.Sys.Control(ctx, "stop", Unit); err != nil {
		return nil, err
	}
	now := time.Now
	if h.Now != nil {
		now = h.Now
	}
	res.OldDBPath = c.DBPath + ".before-join-" + now().UTC().Format("20060102T150405Z")
	if err := os.Rename(c.DBPath, res.OldDBPath); err != nil {
		return nil, err
	}
	if err := mkdirOwned(c.DBPath); err != nil {
		return nil, err
	}
	key := c.KeyFile
	if key == "" {
		key = defaultKey
	}
	if err := writeOwned(key, s.KeyFile, 0o400); err != nil {
		return nil, err
	}
	sec := secrets{Admin: account{userAdmin, s.Passwords[userAdmin]}, Backup: account{userBackup, s.Passwords[userBackup]}}
	if err := writePrivate(h.Paths.Secrets, sec.render()); err != nil {
		return nil, err
	}
	if err := setExporterURI(h.Paths.ExporterEnv, s.Passwords[userExporter], c.Port); err != nil {
		return nil, err
	}

	prog("starting mongod with an empty data directory: it waits for the primary to add it", 0.6)
	if err := h.Sys.Control(ctx, "start", Unit); err != nil {
		return nil, fmt.Errorf("%w (the old data is in %s)", err, res.OldDBPath)
	}
	if err := h.waitAlive(ctx, c); err != nil {
		return nil, fmt.Errorf("%w (the old data is in %s)", err, res.OldDBPath)
	}
	// it answers with the new password once the initial sync has copied the users
	_ = h.Sys.Control(ctx, "restart", ExporterUnit)
	return json.Marshal(res)
}

func (h RSJoin) Postcheck(context.Context, api.Job, jobrunner.Progress) error { return nil }

func mkdirOwned(path string) error {
	u, err := user.Lookup(osUser)
	if err != nil {
		return err
	}
	uid, _ := strconv.Atoi(u.Uid)
	gid, _ := strconv.Atoi(u.Gid)
	if err := os.Mkdir(path, 0o750); err != nil {
		return err
	}
	return os.Chown(path, uid, gid)
}

// RSMemberAdd adds a prepared server to this primary's replica set.
type RSMemberAdd struct {
	*Engine
	// Poll is the wait between status reads (default 5s).
	Poll time.Duration
}

func (h RSMemberAdd) parse(j api.Job) (api.RSMemberAddParams, error) {
	var p api.RSMemberAddParams
	if err := json.Unmarshal(j.Params, &p); err != nil {
		return p, fmt.Errorf("params: %w", err)
	}
	if p.Engine != api.EngineMongoDB {
		return p, fmt.Errorf("engine %q: rs_member_add is for mongodb", p.Engine)
	}
	if !memberHost.MatchString(p.Member) {
		return p, fmt.Errorf("member %q is not host:port", p.Member)
	}
	if p.WaitHours <= 0 {
		p.WaitHours = 24
	}
	return p, nil
}

func (h RSMemberAdd) Precheck(ctx context.Context, j api.Job, prog jobrunner.Progress) error {
	if _, err := h.parse(j); err != nil {
		return err
	}
	if !h.Managed() {
		return errors.New("MongoDB is not managed by the agent on this host")
	}
	cl, _, err := h.admin()
	if err != nil {
		return err
	}
	defer cl.Disconnect(context.WithoutCancel(ctx))
	var hl hello
	if err := run(ctx, cl, "admin", bsonCmd("hello"), &hl); err != nil {
		return err
	}
	if !hl.IsWritablePrimary {
		return errors.New("this member is not the primary")
	}
	return nil
}

// rsConfig reads replSetGetConfig's config document.
func rsConfig(ctx context.Context, run func(context.Context, bson.D, any) error) (bson.M, error) {
	var r struct {
		Config bson.M `bson:"config"`
	}
	if err := run(ctx, bson.D{{Key: "replSetGetConfig", Value: 1}}, &r); err != nil {
		return nil, err
	}
	return r.Config, nil
}

func members(cfg bson.M) []bson.M {
	var out []bson.M
	if a, ok := cfg["members"].(bson.A); ok {
		for _, m := range a {
			switch v := m.(type) {
			case bson.M:
				out = append(out, v)
			case bson.D:
				mm := bson.M{}
				for _, e := range v {
					mm[e.Key] = e.Value
				}
				out = append(out, mm)
			}
		}
	}
	return out
}

func num(v any) int64 {
	switch n := v.(type) {
	case int32:
		return int64(n)
	case int64:
		return n
	case float64:
		return int64(n)
	case int:
		return int64(n)
	}
	return 0
}

// votersAfter is how many joining members get a vote: as many as fit while the voting
// members stay odd and at most 7 (MongoDB's limit).
func votersAfter(voters, joining int) int {
	n := min(joining, 7-voters)
	for n > 0 && (voters+n)%2 == 0 {
		n--
	}
	return max(n, 0)
}

// addMember returns cfg with the member added without a vote, tagged as joining.
func addMember(cfg bson.M, host string) (bson.M, error) {
	ms := members(cfg)
	var maxID int64 = -1
	for _, m := range ms {
		if m["host"] == host {
			return nil, nil // already there: a resumed job
		}
		maxID = max(maxID, num(m["_id"]))
	}
	a := bson.A{}
	for _, m := range ms {
		a = append(a, m)
	}
	a = append(a, bson.M{"_id": maxID + 1, "host": host, "priority": 0, "votes": 0, "tags": bson.M{joiningTag: "joining"}})
	out := bson.M{}
	for k, v := range cfg {
		out[k] = v
	}
	out["members"] = a
	out["version"] = num(cfg["version"]) + 1
	return out, nil
}

// promote returns cfg with one joining member given a vote and priority 1.
func promote(cfg bson.M, host string) bson.M {
	a := bson.A{}
	for _, m := range members(cfg) {
		if m["host"] == host {
			c := bson.M{}
			for k, v := range m {
				c[k] = v
			}
			c["votes"], c["priority"] = 1, 1
			if t, ok := c["tags"].(bson.M); ok {
				nt := bson.M{}
				for k, v := range t {
					if k != joiningTag {
						nt[k] = v
					}
				}
				c["tags"] = nt
			}
			m = c
		}
		a = append(a, m)
	}
	out := bson.M{}
	for k, v := range cfg {
		out[k] = v
	}
	out["members"] = a
	out["version"] = num(cfg["version"]) + 1
	return out
}

func joining(m bson.M) bool {
	t, ok := m["tags"].(bson.M)
	if !ok {
		if d, ok := m["tags"].(bson.D); ok {
			for _, e := range d {
				if e.Key == joiningTag {
					return true
				}
			}
		}
		return false
	}
	_, ok = t[joiningTag]
	return ok
}

func (h RSMemberAdd) Run(ctx context.Context, j api.Job, prog jobrunner.Progress) (json.RawMessage, error) {
	p, err := h.parse(j)
	if err != nil {
		return nil, err
	}
	cl, _, err := h.admin()
	if err != nil {
		return nil, err
	}
	defer cl.Disconnect(context.WithoutCancel(ctx))
	cmd := func(ctx context.Context, c bson.D, out any) error { return run(ctx, cl, "admin", c, out) }
	res := api.RSMemberAddResult{Member: p.Member}

	cfg, err := rsConfig(ctx, cmd)
	if err != nil {
		return nil, err
	}
	next, err := addMember(cfg, p.Member)
	if err != nil {
		return nil, err
	}
	if next != nil {
		prog("adding "+p.Member+" without a vote (priority 0, votes 0)", 0.1)
		if err := cmd(ctx, bson.D{{Key: "replSetReconfig", Value: next}}, nil); err != nil {
			return nil, fmt.Errorf("replSetReconfig: %w", err)
		}
	}

	poll := h.Poll
	if poll <= 0 {
		poll = 5 * time.Second
	}
	deadline := time.Now().Add(time.Duration(p.WaitHours) * time.Hour)
	last := ""
	for {
		var st struct {
			Members []struct {
				Name     string  `bson:"name"`
				StateStr string  `bson:"stateStr"`
				Health   float64 `bson:"health"`
				Message  string  `bson:"lastHeartbeatMessage"`
			} `bson:"members"`
		}
		if err := cmd(ctx, bson.D{{Key: "replSetGetStatus", Value: 1}}, &st); err != nil {
			return nil, err
		}
		state, msg := "", ""
		for _, m := range st.Members {
			if m.Name == p.Member {
				state, msg = m.StateStr, m.Message
			}
		}
		res.State = state
		if state == "SECONDARY" {
			break
		}
		if s := state + " " + msg; s != last {
			prog(fmt.Sprintf("%s is %s %s (initial sync)", p.Member, state, msg), 0.3)
			last = s
		}
		if time.Now().After(deadline) {
			b, _ := json.Marshal(res)
			return b, fmt.Errorf("%s did not become SECONDARY within %dh (%s %s); it stays in the replica set without a vote", p.Member, p.WaitHours, state, msg)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(poll):
		}
	}

	// votes: joining members that finished the sync, while the voting members stay odd
	if cfg, err = rsConfig(ctx, cmd); err != nil {
		return nil, err
	}
	var ready []string
	for _, m := range members(cfg) {
		if num(m["votes"]) > 0 {
			res.Voters++
		}
	}
	var st rsStatus
	if err := cmd(ctx, bson.D{{Key: "replSetGetStatus", Value: 1}}, &st); err != nil {
		return nil, err
	}
	secondary := map[string]bool{}
	for _, m := range st.Members {
		secondary[m.Name] = m.StateStr == "SECONDARY"
	}
	for _, m := range members(cfg) {
		if h, _ := m["host"].(string); joining(m) && secondary[h] {
			ready = append(ready, h)
		}
	}
	// the new member last: an older joining member gets its vote first
	slices.SortStableFunc(ready, func(a, b string) int {
		switch {
		case a == p.Member && b != p.Member:
			return 1
		case b == p.Member && a != p.Member:
			return -1
		}
		return 0
	})
	n := votersAfter(res.Voters, len(ready))
	for _, host := range ready[:n] {
		prog("giving "+host+" a vote", 0.9)
		if cfg, err = rsConfig(ctx, cmd); err != nil {
			return nil, err
		}
		if err := cmd(ctx, bson.D{{Key: "replSetReconfig", Value: promote(cfg, host)}}, nil); err != nil {
			return nil, fmt.Errorf("replSetReconfig (vote for %s): %w", host, err)
		}
		res.Voters++
		if host == p.Member {
			res.Voting = true
		}
	}
	if !res.Voting {
		res.Note = fmt.Sprintf("%s stays without a vote so that the voting members stay odd (%d): the next member added gets a vote together with it", p.Member, res.Voters)
	}
	return json.Marshal(res)
}

func (h RSMemberAdd) Postcheck(context.Context, api.Job, jobrunner.Progress) error { return nil }
