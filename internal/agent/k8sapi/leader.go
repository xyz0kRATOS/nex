package k8sapi

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"time"
)

// LeaderElector runs a function on exactly one replica at a time, using a
// coordination.k8s.io/v1 Lease as the lock (the same scheme as client-go's
// leaderelection package, simplified): the holder renews the lease every
// RetryPeriod; others take it over once it has not been renewed for
// LeaseDuration. Updates carry the lease's resourceVersion, so two candidates
// can never both win.
type LeaderElector struct {
	Client    *Client
	Namespace string
	Name      string
	Identity  string

	LeaseDuration time.Duration // default 15s
	RetryPeriod   time.Duration // default 5s
	Log           *slog.Logger
	Now           func() time.Time
}

func (le *LeaderElector) defaults() {
	if le.LeaseDuration <= 0 {
		le.LeaseDuration = 15 * time.Second
	}
	if le.RetryPeriod <= 0 {
		le.RetryPeriod = 5 * time.Second
	}
	if le.Now == nil {
		le.Now = time.Now
	}
	if le.Log == nil {
		le.Log = slog.New(slog.DiscardHandler)
	}
}

func (le *LeaderElector) path() string {
	return "/apis/coordination.k8s.io/v1/namespaces/" + le.Namespace + "/leases/" + le.Name
}

// Run blocks until ctx is cancelled, calling lead while this instance holds
// the lease. lead's context is cancelled when leadership is lost.
func (le *LeaderElector) Run(ctx context.Context, lead func(ctx context.Context)) {
	le.defaults()
	var (
		leading   bool
		lastRenew time.Time
		cancel    = context.CancelFunc(func() {})
		wg        sync.WaitGroup
	)
	stepDown := func(why string) {
		if !leading {
			return
		}
		le.Log.Info("lost leadership", "lease", le.Namespace+"/"+le.Name, "reason", why)
		cancel()
		wg.Wait()
		leading = false
	}
	tick := time.NewTicker(le.RetryPeriod)
	defer tick.Stop()
	for {
		held, err := le.tryAcquireOrRenew(ctx)
		switch {
		case ctx.Err() != nil:
		case err != nil:
			le.Log.Debug("lease update failed", "lease", le.Namespace+"/"+le.Name, "err", err)
			// Keep leading until the lease could have expired for others.
			if leading && le.Now().Sub(lastRenew) >= le.LeaseDuration {
				stepDown("renew deadline exceeded")
			}
		case held:
			lastRenew = le.Now()
			if !leading {
				le.Log.Info("became leader", "lease", le.Namespace+"/"+le.Name, "identity", le.Identity)
				lctx, c := context.WithCancel(ctx)
				cancel, leading = c, true
				wg.Go(func() { lead(lctx) })
			}
		default:
			stepDown("lease held by another agent")
		}
		select {
		case <-ctx.Done():
			if leading {
				cancel()
				wg.Wait()
				rctx, rcancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
				le.release(rctx)
				rcancel()
			}
			return
		case <-tick.C:
		}
	}
}

// tryAcquireOrRenew reports whether this instance holds the lease afterwards.
func (le *LeaderElector) tryAcquireOrRenew(ctx context.Context) (bool, error) {
	now := le.Now()
	nowS := now.UTC().Format(MicroTimeFormat)
	dur := int32(min(max(le.LeaseDuration/time.Second, 1), 3600))
	var cur Lease
	err := le.Client.Get(ctx, le.path(), nil, &cur)
	if IsNotFound(err) {
		zero := int32(0)
		l := Lease{
			APIVersion: "coordination.k8s.io/v1", Kind: "Lease",
			Metadata: ObjectMeta{Name: le.Name, Namespace: le.Namespace},
			Spec: LeaseSpec{
				HolderIdentity: &le.Identity, LeaseDurationSeconds: &dur,
				AcquireTime: &nowS, RenewTime: &nowS, LeaseTransitions: &zero,
			},
		}
		err := le.Client.Send(ctx, http.MethodPost, "/apis/coordination.k8s.io/v1/namespaces/"+le.Namespace+"/leases", l, nil)
		if IsConflict(err) {
			return false, nil // someone else created it first
		}
		return err == nil, err
	}
	if err != nil {
		return false, err
	}
	holder := ""
	if cur.Spec.HolderIdentity != nil {
		holder = *cur.Spec.HolderIdentity
	}
	if holder != le.Identity && holder != "" && !le.expired(cur, now) {
		return false, nil
	}
	if holder != le.Identity {
		n := int32(0)
		if cur.Spec.LeaseTransitions != nil {
			n = *cur.Spec.LeaseTransitions
		}
		n++
		cur.Spec.LeaseTransitions = &n
		cur.Spec.AcquireTime = &nowS
	}
	cur.Spec.HolderIdentity = &le.Identity
	cur.Spec.RenewTime = &nowS
	cur.Spec.LeaseDurationSeconds = &dur
	cur.APIVersion, cur.Kind = "coordination.k8s.io/v1", "Lease"
	err = le.Client.Send(ctx, http.MethodPut, le.path(), cur, nil)
	if IsConflict(err) {
		return false, nil // lost the race (or a stale read); retry next period
	}
	return err == nil, err
}

func (le *LeaderElector) expired(l Lease, now time.Time) bool {
	if l.Spec.RenewTime == nil {
		return true
	}
	t, ok := ParseMicroTime(*l.Spec.RenewTime)
	if !ok {
		return true
	}
	d := le.LeaseDuration
	if l.Spec.LeaseDurationSeconds != nil && *l.Spec.LeaseDurationSeconds > 0 {
		d = time.Duration(*l.Spec.LeaseDurationSeconds) * time.Second
	}
	return now.After(t.Add(d))
}

// release hands the lease back so another agent takes over immediately
// instead of after LeaseDuration.
func (le *LeaderElector) release(ctx context.Context) {
	var cur Lease
	if err := le.Client.Get(ctx, le.path(), nil, &cur); err != nil {
		return
	}
	if cur.Spec.HolderIdentity == nil || *cur.Spec.HolderIdentity != le.Identity {
		return
	}
	empty := ""
	one := int32(1)
	cur.Spec.HolderIdentity = &empty
	cur.Spec.LeaseDurationSeconds = &one
	cur.APIVersion, cur.Kind = "coordination.k8s.io/v1", "Lease"
	_ = le.Client.Send(ctx, http.MethodPut, le.path(), cur, nil)
}
