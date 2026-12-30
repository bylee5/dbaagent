package logship

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs/types"

	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/api"
)

// log_source_browse (docs/log-collection.md 9 ②): before a person makes a source, the collector
// lists what is there with its own role, so the web form offers names to pick instead of names to
// type. It reads names, sizes and times only, never log lines, and lists no buckets (a bucket is
// typed: s3:ListAllMyBuckets is not asked for).

const (
	browseGroups = 1000             // log groups a list keeps: the web form filters them as one types
	browseMax    = 200              // other items a list keeps
	browseTime   = 60 * time.Second // the whole browse
)

// Browse runs a log_source_browse.
func (m *Manager) Browse(ctx context.Context, p api.LogBrowseRequest) api.LogBrowseResult {
	ctx, cancel := context.WithTimeout(ctx, browseTime)
	defer cancel()
	rm := newRemoteManager(m, m.o.remote)
	r := &sourceRunner{rm: rm, src: api.LogSource{Kind: p.Kind, Env: p.Env, Location: p.Location}}
	var res api.LogBrowseResult
	var err error
	switch {
	case p.Kind == api.LogKindS3:
		err = r.browseS3(ctx, &res)
	case p.Group != "":
		err = r.browseStreams(ctx, p.Group, &res)
	default:
		err = r.browseGroups(ctx, p.Pattern, &res)
	}
	if err != nil {
		res.Error = err.Error()
	}
	return res
}

func (r *sourceRunner) browseGroups(ctx context.Context, pattern string, res *api.LogBrowseResult) error {
	c, err := r.cwClient(ctx)
	if err != nil {
		return err
	}
	in := &cloudwatchlogs.DescribeLogGroupsInput{}
	if pre := r.src.Location.GroupPrefix; pre != "" {
		in.LogGroupNamePrefix = aws.String(pre)
	} else if pattern != "" {
		in.LogGroupNamePattern = aws.String(pattern)
	}
	for {
		page, err := c.DescribeLogGroups(ctx, in)
		if err != nil {
			return err
		}
		for _, g := range page.LogGroups {
			if len(res.Groups) == browseGroups {
				res.More = true
				return nil
			}
			res.Groups = append(res.Groups, api.LogBrowseItem{Name: aws.ToString(g.LogGroupName), Bytes: aws.ToInt64(g.StoredBytes)})
		}
		if aws.ToString(page.NextToken) == "" {
			return nil
		}
		in.NextToken = page.NextToken
	}
}

// browseStreams lists a group's streams, newest first. CloudWatch cannot sort by time under a
// name prefix, so with a stream prefix the order is by name and the newest are put first here.
func (r *sourceRunner) browseStreams(ctx context.Context, group string, res *api.LogBrowseResult) error {
	c, err := r.cwClient(ctx)
	if err != nil {
		return err
	}
	in := &cloudwatchlogs.DescribeLogStreamsInput{LogGroupName: aws.String(group), Limit: aws.Int32(50)}
	if pre := r.src.Location.StreamPrefix; pre != "" {
		in.LogStreamNamePrefix = aws.String(pre)
	} else {
		in.OrderBy, in.Descending = types.OrderByLastEventTime, aws.Bool(true)
	}
	for {
		page, err := c.DescribeLogStreams(ctx, in)
		if err != nil {
			return err
		}
		for _, s := range page.LogStreams {
			if len(res.Streams) == browseMax {
				res.More = true
				break
			}
			it := api.LogBrowseItem{Name: aws.ToString(s.LogStreamName)}
			if ms := aws.ToInt64(s.LastEventTimestamp); ms > 0 {
				t := time.UnixMilli(ms).UTC()
				it.Last = &t
			}
			res.Streams = append(res.Streams, it)
		}
		if res.More || aws.ToString(page.NextToken) == "" {
			break
		}
		in.NextToken = page.NextToken
	}
	sort.SliceStable(res.Streams, func(i, j int) bool {
		a, b := res.Streams[i].Last, res.Streams[j].Last
		return a != nil && (b == nil || a.After(*b))
	})
	return nil
}

func (r *sourceRunner) browseS3(ctx context.Context, res *api.LogBrowseResult) error {
	l := r.src.Location
	b, err := r.bucket(ctx, l.Bucket, l.Region, l.Endpoint, "")
	if err != nil {
		return err
	}
	pres, err := b.Prefixes(ctx, l.Prefix)
	if err != nil {
		return err
	}
	if len(pres) > browseMax {
		pres, res.More = pres[:browseMax], true
	}
	res.Prefixes = pres
	objs, next, err := b.ListPage(ctx, l.Prefix, "")
	if err != nil {
		return err
	}
	for _, o := range objs {
		if len(res.Objects) == browseMax {
			res.More = true
			break
		}
		if o.Key == l.Prefix || strings.Contains(strings.TrimPrefix(o.Key, l.Prefix), "/") {
			continue // deeper keys are under the prefixes above
		}
		t := o.LastModified.UTC()
		res.Objects = append(res.Objects, api.LogBrowseItem{Name: o.Key, Bytes: o.Size, Last: &t})
	}
	if next != "" {
		res.More = true
	}
	return nil
}

// BrowseJob is the log_source_browse job handler.
type BrowseJob struct{ M *Manager }

func (h BrowseJob) params(j api.Job) (api.LogBrowseRequest, error) {
	var p api.LogBrowseRequest
	if err := json.Unmarshal(j.Params, &p); err != nil {
		return p, fmt.Errorf("params: %w", err)
	}
	if h.M == nil {
		return p, errors.New("log analysis is off on this agent")
	}
	return p, p.Validate()
}

func (h BrowseJob) Precheck(_ context.Context, j api.Job, _ jobrunner.Progress) error {
	_, err := h.params(j)
	return err
}

func (h BrowseJob) Run(ctx context.Context, j api.Job, _ jobrunner.Progress) (json.RawMessage, error) {
	p, err := h.params(j)
	if err != nil {
		return nil, err
	}
	// the job succeeds when the browse ran; result.error says what AWS refused
	return json.Marshal(h.M.Browse(ctx, p))
}

func (BrowseJob) Postcheck(context.Context, api.Job, jobrunner.Progress) error { return nil }
