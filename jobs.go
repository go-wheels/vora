package vora

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/go-wheels/vora/internal/aliyun"
	"github.com/go-wheels/vora/internal/db"
	"github.com/go-wheels/vora/internal/protocol"
	"github.com/jackc/pgx/v5"
)

type job db.ClaimJobRow

// Leave headroom inside the two-minute lease for both database phases.
// A long-lived host transaction must not block every worker indefinitely.
const (
	jobDBTimeout    = 10 * time.Second
	jobCloudTimeout = 90 * time.Second
	proofTimeout    = 2 * time.Minute
)

func enqueue(ctx context.Context, tx pgx.Tx, kind, target string) error {
	return db.New(tx).EnqueueJob(ctx, db.EnqueueJobParams{
		ID: id(), Kind: kind, Target: target, TaskID: id(),
	})
}

func discardVersion(ctx context.Context, tx pgx.Tx, kind MediaKind, v string, delay time.Duration) error {
	return enqueueDeletes(ctx, db.New(tx), appendVersionKeys(nil, kind, v), delay)
}

// An in-flight OSS write can land after a failed invocation becomes terminal.
// Leave the same margin for all discarded attempts, including automatic retries.
const failedVersionGrace = 26 * time.Hour

// Coalesce local hints. PostgreSQL owns the queue, so a missed hint or an
// enqueue on another host is always covered by the next poll.
func (m *Media) wakeJobs() {
	select {
	case m.jobsReady <- struct{}{}:
	default:
	}
}

// Run may run on multiple hosts. All state transitions are fenced by the lease
// and, for a rendition, the pending version. Workers hold no connection while waiting for FC.
func (m *Media) Run(ctx context.Context) error {
	// Share one idle poll across the workers. A successful claim wakes a
	// peer before starting slow cloud I/O, so a backlog still runs in parallel.
	poll := time.NewTimer(m.cfg.PollInterval)
	defer poll.Stop()
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for {
				select {
				case <-ctx.Done():
					return
				case <-poll.C:
				case <-m.jobsReady:
				}
				for ctx.Err() == nil {
					ran, err := m.RunOnce(ctx)
					if err != nil && ctx.Err() == nil {
						m.cfg.Logger.Error("vora job loop", "error", err)
					}
					if !ran || err != nil {
						// Measure from the empty scan. A fixed tick just before
						// a rescheduled job is due would add another interval.
						poll.Reset(m.cfg.PollInterval)
						break
					}
				}
			}
		})
	}
	m.wakeJobs()
	defer wg.Wait()
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		if err := m.Sweep(ctx); err != nil && ctx.Err() == nil {
			m.cfg.Logger.Error("vora sweep", "error", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		case <-m.sweepReady:
		}
	}
}

// RunOnce claims at most one job and reports whether work was available.
func (m *Media) RunOnce(ctx context.Context) (bool, error) {
	claim, cancel := context.WithTimeout(ctx, jobDBTimeout)
	row, err := db.New(m.cfg.DB).ClaimJob(claim, db.ClaimJobParams{Lease: id(), Profile: m.cfg.Profile})
	cancel()
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	m.wakeJobs()
	j := job(row)
	op, cancel := context.WithTimeout(ctx, jobCloudTimeout)
	out, err := m.execute(op, j)
	cancel()
	if err != nil {
		return true, err
	}
	ctx, cancel = context.WithTimeout(ctx, jobDBTimeout)
	defer cancel()
	commit := func(tx pgx.Tx) error {
		// Only the current lease holder may change the job or publish side effects.
		current, err := db.New(tx).LockJobLease(ctx, j.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil || current != j.Lease {
			return err
		}
		return m.settle(ctx, tx, j, out)
	}
	err = m.tx(ctx, commit)
	if errors.Is(err, errLateProof) {
		// Roll back the asset and any new rendition before rejecting the
		// proof. The second transaction checks the lease and session again.
		out.result.Error = "timeout"
		err = m.tx(ctx, commit)
	}
	return true, err
}

// A nil result with no cloud error means the task is still running.
type outcome struct {
	result   *protocol.Result
	cloudErr error
	input    int64
	drain    bool
}

func (m *Media) execute(ctx context.Context, j job) (outcome, error) {
	out := outcome{result: &protocol.Result{ID: j.TaskID}}
	switch j.Kind {
	case "delete":
		out.cloudErr = m.deleteUnused(ctx, j.Target)
	case "abort":
		out.cloudErr = m.cloud.Abort(ctx, j.Target, j.MultipartID)
	case "result":
		out.cloudErr = m.cloud.DeleteResult(ctx, j.Target)
	case "seal":
		out.cloudErr = m.seal(ctx, j.Target)
	case "prove", "verify", "transcode":
		return m.advanceFC(ctx, j)
	default:
		return outcome{}, errors.New("unknown job kind")
	}
	return out, nil
}

func (m *Media) advanceFC(ctx context.Context, j job) (outcome, error) {
	retired := outcome{result: &protocol.Result{ID: j.TaskID, Error: "abandoned"}}
	if j.Phase == "drain" {
		// Poll by ID only. Never resend a canceled proof or use its verdict.
		// The outer bound includes FC queueing and the worker execution limit.
		if time.Since(j.StartedAt) < 12*time.Minute {
			r, err := m.cloud.Poll(ctx, protocol.Task{ID: j.TaskID, Kind: j.Kind})
			retired.drain = !errors.Is(err, aliyun.ErrTaskFailed) && (err != nil || r == nil || r.ID != j.TaskID)
		}
		return retired, nil
	}
	task, err := m.payload(ctx, j)
	if errors.Is(err, pgx.ErrNoRows) {
		retired.drain = j.Kind == "prove" && j.mayHaveRun()
		return retired, nil
	}
	if err != nil {
		return outcome{}, err
	}
	if j.Kind == "prove" {
		if j.expired() {
			retired.result.Error = "timeout"
			retired.drain = j.mayHaveRun()
			return retired, nil
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, j.StartedAt.Add(proofTimeout))
		defer cancel()
	}
	if j.Phase == "send" && !j.expired() {
		return outcome{cloudErr: m.cloud.Submit(ctx, task), input: task.Size}, nil
	}
	// Recover a result written while the host was down before declaring a timeout.
	r, err := m.cloud.Poll(ctx, task)
	if r != nil && r.ID != j.TaskID {
		return outcome{cloudErr: errors.New("wrong task result")}, nil
	}
	if err == nil && j.expired() && (r == nil || j.Kind == "prove") {
		return outcome{result: &protocol.Result{ID: j.TaskID, Error: "timeout"}, input: task.Size, drain: r == nil && j.Kind == "prove"}, nil
	}
	return outcome{result: r, cloudErr: err, input: task.Size}, nil
}

func (m *Media) settle(ctx context.Context, tx pgx.Tx, j job, out outcome) error {
	cleanup := j.Kind == "delete" || j.Kind == "abort" || j.Kind == "result"
	if out.cloudErr != nil {
		// Only confirmed terminal failures start another attempt and prefix.
		terminal := errors.Is(out.cloudErr, aliyun.ErrTaskFailed)
		if !terminal && (cleanup || !j.expired() || j.Kind != "prove" && j.Failures < 12) {
			return m.backoff(ctx, tx, j)
		}
		if terminal && j.Attempt < 2 && j.Kind != "prove" {
			return retryTask(ctx, tx, j)
		}
		out.drain = j.Kind == "prove" && !terminal
		out.result = &protocol.Result{ID: j.TaskID, Error: "task_failed"}
	}
	r := out.result
	if r == nil {
		delay := m.cfg.PollInterval
		if j.Kind == "transcode" && j.Phase == "poll" && time.Since(j.StartedAt) > time.Minute {
			delay = max(delay, 15*time.Second)
		}
		return reschedule(ctx, tx, j, "poll", delay)
	}
	if !cleanup {
		if j.Phase != "drain" {
			if err := m.finish(ctx, tx, j, r); err != nil {
				return err
			}
		}
		if out.drain {
			var delay time.Duration
			if j.Phase == "drain" {
				delay = 10 * time.Second
			}
			return reschedule(ctx, tx, j, "drain", delay)
		}
		// A canceled or expired job that never ran has no result to delete.
		// Leave unconfirmed results to the task/ lifecycle rule.
		if j.Kind != "seal" && j.mayHaveRun() && out.cloudErr == nil {
			if err := enqueue(ctx, tx, "result", j.TaskID); err != nil {
				return err
			}
		}
	}
	return db.New(tx).FinishJob(ctx, db.FinishJobParams{
		ID: j.ID, Error: r.Error, ElapsedMS: r.ElapsedMS, InputBytes: out.input, OutputBytes: r.OutputBytes,
	})
}

func reschedule(ctx context.Context, tx pgx.Tx, j job, phase string, delay time.Duration) error {
	// Start the execution budget once, at confirmed delivery. A proof's
	// deadline always includes queueing and submission retries.
	return db.New(tx).RescheduleJob(ctx, db.RescheduleJobParams{ID: j.ID, Phase: phase, DelayMS: delay.Milliseconds()})
}

func (m *Media) backoff(ctx context.Context, tx pgx.Tx, j job) error {
	delay := min(300, 1<<min(j.Failures, 12))
	if j.Kind == "prove" {
		delay = min(delay, 10)
	}
	if j.Failures >= 3 {
		m.cfg.Logger.Warn("vora retry", "kind", j.Kind, "job", j.ID, "failures", j.Failures+1)
	}
	return db.New(tx).BackoffJob(ctx, db.BackoffJobParams{ID: j.ID, DelaySeconds: int64(delay)})
}

func (j job) mayHaveRun() bool {
	return j.Phase != "send" || j.Failures > 0 || j.Reclaimed
}

func (j job) expired() bool {
	age := time.Since(j.StartedAt)
	switch j.Kind {
	case "prove":
		return age > proofTimeout
	case "verify":
		return age > 70*time.Minute
	case "seal":
		return age > 30*time.Minute
	case "transcode":
		return age > 25*time.Hour
	}
	return false
}

func (m *Media) seal(ctx context.Context, uploadID string) error {
	input, err := db.New(m.cfg.DB).GetSealInput(ctx, uploadID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var parts []Part
	if err = json.Unmarshal(input.Manifest, &parts); err != nil {
		return err
	}
	// Complete may return NoSuchUpload on a replay. A sealed key has only
	// one writer, so a matching HEAD is authoritative even in that case.
	completeErr := m.cloud.Complete(ctx, input.ObjectKey, input.UploadID, parts)
	n, err := m.cloud.Head(ctx, input.ObjectKey)
	if err != nil {
		return err
	}
	if n == input.Size {
		return nil
	}
	if completeErr != nil {
		return completeErr
	}
	return errors.New("sealed size mismatch")
}

func retryTask(ctx context.Context, tx pgx.Tx, j job) error {
	q := db.New(tx)
	next := id()
	if err := enqueue(ctx, tx, "result", j.TaskID); err != nil {
		return err
	}
	if j.Kind == "transcode" {
		kind, err := q.RetryRendition(ctx, db.RetryRenditionParams{
			BlobID: j.Target, Profile: j.Profile, Pending: j.TaskID, NextTask: next,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return q.AbandonJob(ctx, j.ID)
		}
		if err != nil {
			return err
		}
		if err = discardVersion(ctx, tx, MediaKind(kind), j.TaskID, failedVersionGrace); err != nil {
			return err
		}
	}
	return q.RetryJob(ctx, db.RetryJobParams{ID: j.ID, TaskID: next, DelaySeconds: 5 << j.Attempt})
}

func (m *Media) payload(ctx context.Context, j job) (protocol.Task, error) {
	q := db.New(m.cfg.DB)
	t := protocol.Task{ID: j.TaskID, Kind: j.Kind}
	switch j.Kind {
	case "transcode":
		input, err := q.GetTranscodeInput(ctx, db.GetTranscodeInputParams{
			BlobID: j.Target, Profile: j.Profile, Pending: j.TaskID,
		})
		t.Version, t.Profile = j.TaskID, j.Profile
		t.Key, t.Size, t.MediaKind = input.ObjectKey, input.Size, MediaKind(input.Kind)
		return t, err
	case "verify":
		input, err := q.GetVerifyInput(ctx, j.Target)
		t.Key, t.Size = input.ObjectKey, input.Size
		return t, err
	case "prove":
		input, err := q.GetProofInput(ctx, j.Target)
		t.Key, t.Size, t.Nonce, t.Proof = input.ObjectKey, input.Size, input.Nonce, input.Proof
		return t, err
	default:
		return t, errors.New("unknown job")
	}
}
