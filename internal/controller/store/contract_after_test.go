package store

import (
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

// TestContractJobAfter: a job waits for its After job on another agent, starts when it
// succeeded, and is canceled when it ended otherwise (docs/ha.md 6).
func TestContractJobAfter(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		mustAgent(t, s, "src", "db-src")
		mustAgent(t, s, "rep", "db-rep")
		mustJob(t, s, "j-a", "src", t0, nil)
		mustJob(t, s, "j-b", "rep", t0.Add(time.Second), func(j *api.Job) { j.After = "j-a" })
		if j, _ := s.GetJob(ctx, "j-b"); j.After != "j-a" {
			t.Fatalf("after not stored: %+v", j)
		}
		if j, err := s.ClaimNextJob(ctx, "rep", t0.Add(time.Minute)); err != nil || j != nil {
			t.Fatalf("claimed before its after job: %v %v", j, err)
		}
		if j, err := s.ClaimNextJob(ctx, "src", t0.Add(time.Minute)); err != nil || j == nil || j.ID != "j-a" {
			t.Fatalf("src: %v %v", j, err)
		}
		finish(t, s, "j-a", api.JobSucceeded, t0.Add(2*time.Minute))
		if j, err := s.ClaimNextJob(ctx, "rep", t0.Add(3*time.Minute)); err != nil || j == nil || j.ID != "j-b" {
			t.Fatalf("rep after success: %v %v", j, err)
		}

		mustJob(t, s, "j-c", "src", t0.Add(10*time.Minute), nil)
		mustJob(t, s, "j-d", "rep", t0.Add(11*time.Minute), func(j *api.Job) { j.After = "j-c" })
		if _, err := s.ClaimNextJob(ctx, "src", t0.Add(12*time.Minute)); err != nil {
			t.Fatal(err)
		}
		finish(t, s, "j-c", api.JobFailed, t0.Add(13*time.Minute))
		if j, err := s.ClaimNextJob(ctx, "rep", t0.Add(14*time.Minute)); err != nil || j != nil {
			t.Fatalf("claimed after a failure: %v %v", j, err)
		}
		d, _ := s.GetJob(ctx, "j-d")
		if d.State != api.JobCanceled || !strings.Contains(d.Message, "j-c") || !strings.Contains(d.Message, "FAILED") {
			t.Fatalf("j-d: %+v", d)
		}
	})
}
