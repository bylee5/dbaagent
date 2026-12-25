package mongodb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/api"
)

// MongoDB switchover (docs/ha.md 7.2) and member removal (7.3), both run on the PRIMARY.

// maxPriority is MongoDB's largest member priority.
const maxPriority = 1000

// primaryPrecheck checks MongoDB is managed here and this member is the PRIMARY.
func (e *Engine) primaryPrecheck(ctx context.Context) error {
	if !e.Managed() {
		return errors.New("MongoDB is not managed by the agent on this host")
	}
	cl, _, err := e.admin()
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

// RSStepDown hands the PRIMARY to a chosen SECONDARY.
type RSStepDown struct {
	*Engine
	// Poll is the wait between status reads (default 2s).
	Poll time.Duration
}

func (h RSStepDown) parse(j api.Job) (api.RSStepDownParams, error) {
	var p api.RSStepDownParams
	if err := json.Unmarshal(j.Params, &p); err != nil {
		return p, fmt.Errorf("params: %w", err)
	}
	if p.Engine != api.EngineMongoDB {
		return p, fmt.Errorf("engine %q: rs_stepdown is for mongodb", p.Engine)
	}
	if !memberHost.MatchString(p.Target) {
		return p, fmt.Errorf("target %q is not host:port", p.Target)
	}
	if p.WaitSeconds <= 0 {
		p.WaitSeconds = 120
	}
	return p, nil
}

func (h RSStepDown) Precheck(ctx context.Context, j api.Job, _ jobrunner.Progress) error {
	if _, err := h.parse(j); err != nil {
		return err
	}
	return h.primaryPrecheck(ctx)
}

// raisePriority returns cfg with target's priority above every other member's, nil when it
// already is. It refuses a target without a vote or not in the set.
func raisePriority(cfg bson.M, target string) (bson.M, int64, error) {
	var top, cur int64
	found := false
	for _, m := range members(cfg) {
		p := priorityOf(m)
		if m["host"] == target {
			found = true
			cur = p
			if num(m["votes"]) == 0 {
				return nil, 0, fmt.Errorf("%s has no vote and cannot become the primary (add its vote first)", target)
			}
			continue
		}
		top = max(top, p)
	}
	if !found {
		return nil, 0, fmt.Errorf("%s is not a member of the replica set", target)
	}
	if cur > top {
		return nil, cur, nil
	}
	if top >= maxPriority {
		return nil, 0, fmt.Errorf("another member has priority %d: lower it first", top)
	}
	next := top + 1
	a := bson.A{}
	for _, m := range members(cfg) {
		if m["host"] == target {
			c := bson.M{}
			for k, v := range m {
				c[k] = v
			}
			c["priority"] = next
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
	return out, next, nil
}

// priorityOf is a member's priority (1 when not set; MongoDB may store it as a double).
func priorityOf(m bson.M) int64 {
	v, ok := m["priority"]
	if !ok {
		return 1
	}
	return num(v)
}

func (h RSStepDown) Run(ctx context.Context, j api.Job, prog jobrunner.Progress) (json.RawMessage, error) {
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
	res := api.RSStepDownResult{Target: p.Target}
	status := func() (primary, target string, err error) {
		var st rsStatus
		if err := cmd(ctx, bson.D{{Key: "replSetGetStatus", Value: 1}}, &st); err != nil {
			return "", "", err
		}
		for _, m := range st.Members {
			if m.StateStr == "PRIMARY" {
				primary = m.Name
			}
			if m.Name == p.Target {
				target = m.StateStr
			}
		}
		return primary, target, nil
	}

	pri, state, err := status()
	if err != nil {
		return nil, err
	}
	if pri == p.Target { // a resumed job
		res.Primary = pri
		return json.Marshal(res)
	}
	if state != "SECONDARY" {
		return nil, fmt.Errorf("%s is %s, not SECONDARY", p.Target, state)
	}
	cfg, err := rsConfig(ctx, cmd)
	if err != nil {
		return nil, err
	}
	next, prio, err := raisePriority(cfg, p.Target)
	if err != nil {
		return nil, err
	}
	res.Priority = prio
	if next != nil {
		prog(fmt.Sprintf("raising the priority of %s to %d", p.Target, prio), 0.2)
		if err := cmd(ctx, bson.D{{Key: "replSetReconfig", Value: next}}, nil); err != nil {
			return nil, fmt.Errorf("replSetReconfig: %w", err)
		}
	}
	var hl hello
	if err := cmd(ctx, bsonCmd("hello"), &hl); err == nil && hl.IsWritablePrimary {
		prog("stepping down: "+p.Target+" catches up, then takes over", 0.4)
		// the target may call its election first (priority takeover): then this fails with
		// "not primary", which the status loop below sorts out
		_ = cmd(ctx, bson.D{{Key: "replSetStepDown", Value: 60}, {Key: "secondaryCatchUpPeriodSecs", Value: 30}}, nil)
	}
	poll := h.Poll
	if poll <= 0 {
		poll = 2 * time.Second
	}
	deadline := time.Now().Add(time.Duration(p.WaitSeconds) * time.Second)
	for {
		pri, state, err = status()
		if err == nil && pri == p.Target {
			res.Primary = pri
			prog(p.Target+" is the PRIMARY", 1)
			return json.Marshal(res)
		}
		if time.Now().After(deadline) {
			res.Primary = pri
			b, _ := json.Marshal(res)
			why := fmt.Sprintf("PRIMARY %q, %s %s", pri, p.Target, state)
			if err != nil {
				why = err.Error()
			}
			return b, fmt.Errorf("%s did not become the PRIMARY within %ds (%s); its priority stays %d, so it takes over once it catches up", p.Target, p.WaitSeconds, why, prio)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(poll):
		}
	}
}

func (h RSStepDown) Postcheck(context.Context, api.Job, jobrunner.Progress) error { return nil }

// RSMemberRemove removes a member from this PRIMARY's replica set.
type RSMemberRemove struct {
	*Engine
}

func (h RSMemberRemove) parse(j api.Job) (api.RSMemberRemoveParams, error) {
	var p api.RSMemberRemoveParams
	if err := json.Unmarshal(j.Params, &p); err != nil {
		return p, fmt.Errorf("params: %w", err)
	}
	if p.Engine != api.EngineMongoDB {
		return p, fmt.Errorf("engine %q: rs_member_remove is for mongodb", p.Engine)
	}
	if !memberHost.MatchString(p.Member) {
		return p, fmt.Errorf("member %q is not host:port", p.Member)
	}
	return p, nil
}

func (h RSMemberRemove) Precheck(ctx context.Context, j api.Job, _ jobrunner.Progress) error {
	if _, err := h.parse(j); err != nil {
		return err
	}
	return h.primaryPrecheck(ctx)
}

// removeMember returns cfg without host, and whether host had a vote; nil when host is not
// in the set. healthy says which members answer; removing a voter must leave a majority of
// the remaining voters healthy.
func removeMember(cfg bson.M, host string, healthy map[string]bool) (bson.M, bool, error) {
	var voters, up int
	var hadVote, found bool
	a := bson.A{}
	for _, m := range members(cfg) {
		h, _ := m["host"].(string)
		if h == host {
			found, hadVote = true, num(m["votes"]) > 0
			continue
		}
		if num(m["votes"]) > 0 {
			voters++
			if healthy[h] {
				up++
			}
		}
		a = append(a, m)
	}
	if !found {
		return nil, false, nil
	}
	if voters == 0 {
		return nil, hadVote, fmt.Errorf("%s is the last voting member", host)
	}
	if up < voters/2+1 {
		return nil, hadVote, fmt.Errorf("only %d of the %d voting members left would be up: a majority (%d) is needed to keep writing", up, voters, voters/2+1)
	}
	out := bson.M{}
	for k, v := range cfg {
		out[k] = v
	}
	out["members"] = a
	out["version"] = num(cfg["version"]) + 1
	return out, hadVote, nil
}

func (h RSMemberRemove) Run(ctx context.Context, j api.Job, prog jobrunner.Progress) (json.RawMessage, error) {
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
	res := api.RSMemberRemoveResult{Member: p.Member}

	var st rsStatus
	if err := cmd(ctx, bson.D{{Key: "replSetGetStatus", Value: 1}}, &st); err != nil {
		return nil, err
	}
	healthy, secondary := map[string]bool{}, map[string]bool{}
	for _, m := range st.Members {
		healthy[m.Name] = m.Health > 0
		secondary[m.Name] = m.StateStr == "SECONDARY"
		if m.Name == p.Member && m.Self {
			return nil, errors.New("this member is the primary: switch over first")
		}
	}
	cfg, err := rsConfig(ctx, cmd)
	if err != nil {
		return nil, err
	}
	next, _, err := removeMember(cfg, p.Member, healthy)
	if err != nil {
		return nil, err
	}
	if next != nil {
		prog("removing "+p.Member, 0.3)
		if err := cmd(ctx, bson.D{{Key: "replSetReconfig", Value: next}}, nil); err != nil {
			return nil, fmt.Errorf("replSetReconfig: %w", err)
		}
		res.Removed = true
	}

	// keep the voting members odd with joining members that finished their sync (6.2)
	if cfg, err = rsConfig(ctx, cmd); err != nil {
		return nil, err
	}
	var ready []string
	for _, m := range members(cfg) {
		h, _ := m["host"].(string)
		if num(m["votes"]) > 0 {
			res.Voters++
		} else if joining(m) && secondary[h] {
			ready = append(ready, h)
		}
	}
	for _, host := range ready[:votersAfter(res.Voters, len(ready))] {
		prog("giving "+host+" a vote", 0.8)
		if cfg, err = rsConfig(ctx, cmd); err != nil {
			return nil, err
		}
		if err := cmd(ctx, bson.D{{Key: "replSetReconfig", Value: promote(cfg, host)}}, nil); err != nil {
			return nil, fmt.Errorf("replSetReconfig (vote for %s): %w", host, err)
		}
		res.Voters++
		res.Voted = append(res.Voted, host)
	}
	if res.Voters%2 == 0 {
		res.Note = fmt.Sprintf("%d voting members: when one stops, the others still elect a primary only while a majority (%d) is up; add a member to make it odd", res.Voters, res.Voters/2+1)
	}
	return json.Marshal(res)
}

func (h RSMemberRemove) Postcheck(context.Context, api.Job, jobrunner.Progress) error { return nil }
