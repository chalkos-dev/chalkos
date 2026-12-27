package engine

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/sdk/simnode"
	"github.com/chalkos-dev/chalkos/pkg/testwait"
)

// saveFunc saves the record in the store behind a scriptedStore.
type saveFunc func() (string, error)

// scriptedStore is a store whose saves a test can change. onSave gets each save after the run was
// planned, with the state that the record has for db-1.
type scriptedStore struct {
	Store
	onSave func(state NodeState, save saveFunc) (string, error)
}

func (s *scriptedStore) Save(ctx context.Context, rec *Record, version string) (string, error) {
	save := func() (string, error) { return s.Store.Save(ctx, rec, version) }
	if len(rec.Plan) == 0 || rec.Plan[0].Nodes["db-1"] == nil {
		return save()
	}
	return s.onSave(rec.Plan[0].Nodes["db-1"].State, save)
}

// confirming returns the onSave of a store that passes the saves of db-1's confirmation to attempt,
// with their number from 1 on. Every other save succeeds.
func confirming(attempt func(number int, save saveFunc) (string, error)) func(NodeState, saveFunc) (string, error) {
	number := 0
	return func(state NodeState, save saveFunc) (string, error) {
		if state != Confirming {
			return save()
		}
		number++
		return attempt(number, save)
	}
}

var errDiskFull = errors.New("the disk is full")

// loseAnswer saves the record but returns an error, like a store whose answer was lost.
func loseAnswer(save saveFunc) (string, error) {
	if _, err := save(); err != nil {
		return "", err
	}
	return "", errors.New("the connection broke")
}

// saveTwice carries out the save twice, like a store whose client repeats a request that was already
// carried out. The second one conflicts with the first. It takes a moment, so that the run's next
// save has another time.
func saveTwice(save saveFunc) (string, error) {
	if _, err := save(); err != nil {
		return "", err
	}
	time.Sleep(time.Millisecond)
	return save()
}

// rewrite changes the stored record like another writer.
func rewrite(t *testing.T, store Store, change func(rec *Record)) {
	t.Helper()
	rec, version, err := store.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	change(rec)
	if _, err := store.Save(t.Context(), rec, version); err != nil {
		t.Fatal(err)
	}
}

// onTrial delivers config v2 to db-1 with store, on a trial of a minute that the run confirms. arm,
// if set, changes the engine first.
func onTrial(t *testing.T, ctx context.Context, store Store, arm func(e *Engine)) (*simnode.Cluster, *lines, *Record, error) {
	t.Helper()
	c, e, out := acmeLab(t, acmeDescriptor(t, ""), acmeNodes(1, "")...)
	e.Store = store
	if arm != nil {
		arm(e)
	}
	names := c.Cluster().NodeNames()
	rec, err := runIn(ctx, e, Request{Kind: KindDeliver, Nodes: names, Named: names, All: names, Try: time.Minute})
	return c, out, rec, err
}

// confirmations counts the confirmations that db-1 took.
func confirmations(c *simnode.Cluster) int {
	count := 0
	for _, event := range c.Events() {
		if event == "confirm db-1" {
			count++
		}
	}
	return count
}

// saveWarnings returns the warnings about a record that could not be saved.
func saveWarnings(out *lines) []string {
	var found []string
	for line := range strings.Lines(out.String()) {
		if strings.Contains(line, "save the run record: ") {
			found = append(found, strings.TrimSpace(line))
		}
	}
	return found
}

// TestConfirmationSurvivesFailedSaves proves that a trial is confirmed although saves of the run
// record failed on the way, also if the store had kept the record of a failed save.
func TestConfirmationSurvivesFailedSaves(t *testing.T) {
	for _, tc := range []struct {
		name     string
		onSave   func() func(NodeState, saveFunc) (string, error)
		attempts int
	}{
		{"one failed save", func() func(NodeState, saveFunc) (string, error) {
			return confirming(func(number int, save saveFunc) (string, error) {
				if number == 1 {
					return "", errDiskFull
				}
				return save()
			})
		}, 2},
		{"a lost answer", func() func(NodeState, saveFunc) (string, error) {
			return confirming(func(number int, save saveFunc) (string, error) {
				if number == 1 {
					return loseAnswer(save)
				}
				return save()
			})
		}, 3},
		{"a lost answer before failed saves", func() func(NodeState, saveFunc) (string, error) {
			return confirming(func(number int, save saveFunc) (string, error) {
				switch number {
				case 1:
					return loseAnswer(save)
				case 2, 3:
					return "", errDiskFull
				}
				return save()
			})
		}, 5},
		{"a lost answer after a lost answer", func() func(NodeState, saveFunc) (string, error) {
			return confirming(func(number int, save saveFunc) (string, error) {
				// The second save conflicts with the first, and the third replaces it.
				if number == 1 || number == 3 {
					return loseAnswer(save)
				}
				return save()
			})
		}, 5},
		{"a lost answer that the store repeated itself", func() func(NodeState, saveFunc) (string, error) {
			return confirming(func(number int, save saveFunc) (string, error) {
				if number == 1 {
					return saveTwice(save)
				}
				return save()
			})
		}, 2},
		{"a lost answer that the store repeated itself twice", func() func(NodeState, saveFunc) (string, error) {
			return confirming(func(number int, save saveFunc) (string, error) {
				// The save after the run took its record over is stored and repeated too.
				if number <= 2 {
					return saveTwice(save)
				}
				return save()
			})
		}, 3},
		{"a lost answer to the save after the delivery", func() func(NodeState, saveFunc) (string, error) {
			lost := false
			return func(state NodeState, save saveFunc) (string, error) {
				if state == Trial && !lost {
					lost = true
					return loseAnswer(save)
				}
				return save()
			}
		}, 0},
	} {
		for _, kind := range []string{"memory", "file", "rounding"} {
			t.Run(tc.name+" in the "+kind+" store", func(t *testing.T) {
				dir := t.TempDir()
				testwait.Bubble(t, func(t *testing.T) {
					store := Store(&MemoryStore{})
					switch kind {
					case "file":
						files, err := OpenFileStore(dir, "lab", "test")
						if err != nil {
							t.Fatal(err)
						}
						defer files.Close()
						store = files
					case "rounding":
						store = &roundingStore{}
					}
					onSave, attempts := tc.onSave(), 0
					counted := &scriptedStore{Store: store, onSave: func(state NodeState, save saveFunc) (string, error) {
						if state == Confirming {
							attempts++
						}
						return onSave(state, save)
					}}
					c, out, _, err := onTrial(t, t.Context(), counted, nil)
					if err != nil {
						t.Fatalf("%v\n%s", err, out)
					}
					if got := confirmations(c); got != 1 {
						t.Errorf("%d confirmations: %q", got, c.Events())
					}
					if tc.attempts != 0 && attempts != tc.attempts {
						t.Errorf("%d saves of the confirmation, want %d", attempts, tc.attempts)
					}
					saved, _, err := store.Load(t.Context())
					if err != nil || saved.State != Succeeded || saved.Plan[0].Nodes["db-1"].State != Done {
						t.Errorf("the record says %+v, %v", saved, err)
					}
				})
			})
		}
	}
}

// roundingStore is a MemoryStore that keeps times in whole seconds and redacts free text, as a
// store in the Kubernetes API may do.
type roundingStore struct{ MemoryStore }

func (s *roundingStore) Save(ctx context.Context, rec *Record, version string) (string, error) {
	data, err := json.Marshal(rec)
	if err != nil {
		return "", err
	}
	var kept Record
	if err := json.Unmarshal(data, &kept); err != nil {
		return "", err
	}
	kept.Started, kept.Updated = kept.Started.Truncate(time.Second), kept.Updated.Truncate(time.Second)
	kept.Trail.Last = "<redacted>"
	for _, stage := range kept.Plan {
		for _, nr := range stage.Nodes {
			nr.Dispatched = nr.Dispatched.Truncate(time.Second)
			if nr.Trial != nil {
				nr.Trial.Deadline = nr.Trial.Deadline.Truncate(time.Second)
			}
		}
	}
	return s.MemoryStore.Save(ctx, &kept, version)
}

// TestConfirmationNeedsASave proves that a node is never asked to confirm if the record cannot be
// saved. The run tries until the trial's deadline and warns once. The node then rolls back, and the
// error names the save and not an older answer of the node.
func TestConfirmationNeedsASave(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		attempts, dials := 0, 0
		store := &scriptedStore{Store: &MemoryStore{}, onSave: confirming(func(number int, save saveFunc) (string, error) {
			attempts = number
			if number == 1 {
				return save()
			}
			return "", errDiskFull
		})}
		start := time.Now()
		c, out, rec, err := onTrial(t, t.Context(), store, func(e *Engine) {
			dial := e.Dial
			e.Dial = func(ctx context.Context, name string) (*client.Conn, error) {
				// The first connection delivers the config, and the second is the first confirmation's.
				if dials++; dials == 2 {
					return nil, errors.New("the node is not healthy yet")
				}
				return dial(ctx, name)
			}
		})
		if _, rolledBack := errors.AsType[*TrialRolledBackError](err); !rolledBack || !errors.Is(err, errDiskFull) {
			t.Fatalf("err = %v\n%s", err, out)
		}
		if strings.Contains(err.Error(), "not healthy") {
			t.Errorf("err = %v, want the failed save alone", err)
		}
		if got := confirmations(c); got != 0 {
			t.Errorf("%d confirmations: %q", got, c.Events())
		}
		if took := time.Since(start); attempts < 50 || took < time.Minute {
			t.Errorf("%d saves in %v, want them until the trial's deadline", attempts, took)
		}
		deadline := start.Add(time.Minute).UTC().Format(time.RFC3339)
		want := "db-1: save the run record: the disk is full; trying again until " + deadline + ", because the node is asked to confirm config v2 only once the record is saved"
		if got := saveWarnings(out); len(got) != 1 || got[0] != want {
			t.Errorf("warnings %q, want %q", got, want)
		}
		if rec.State != RolledBack || rec.Plan[0].Nodes["db-1"].State != Pending {
			t.Errorf("run %s, db-1 %+v", rec.State, rec.Plan[0].Nodes["db-1"])
		}
	})
}

// TestConfirmationNamesTheLastFailure proves that a failed save is not named once a later save
// succeeded and the node was asked.
func TestConfirmationNamesTheLastFailure(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		store := &scriptedStore{Store: &MemoryStore{}, onSave: confirming(func(number int, save saveFunc) (string, error) {
			if number == 1 {
				return "", errDiskFull
			}
			return save()
		})}
		dials := 0
		_, out, _, err := onTrial(t, t.Context(), store, func(e *Engine) {
			dial := e.Dial
			e.Dial = func(ctx context.Context, name string) (*client.Conn, error) {
				// The confirmation's connection hangs until the trial's deadline.
				if dials++; dials == 2 {
					<-ctx.Done()
					return nil, ctx.Err()
				}
				return dial(ctx, name)
			}
		})
		if err == nil || errors.Is(err, errDiskFull) || !strings.Contains(err.Error(), "config v2 was not confirmed within its trial: ") {
			t.Errorf("err = %v\n%s", err, out)
		}
	})
}

// TestConfirmationLeavesOthersRecords proves that a confirmation ends at once, without asking the
// node, if the stored record is not one that this run saved. The other writer's record stays.
func TestConfirmationLeavesOthersRecords(t *testing.T) {
	newerFence := func(rec *Record) {
		rec.Fence.Generation++
		rec.Fence.Executor = "other"
	}
	for _, tc := range []struct {
		name string
		// lost says that the store kept the run's first save of the confirmation and lost its
		// answer. Otherwise that save failed. change is what another writer does right before the
		// run's save with the number before, which is then the last. The third save is the one after
		// the run has recognised its own record.
		lost   bool
		change func(rec *Record)
		before int
	}{
		{"a newer fence after a lost answer", true, newerFence, 2},
		{"a newer fence after a failed save", false, newerFence, 2},
		{"another executor with the same generation", true, func(rec *Record) { rec.Fence.Executor = "other" }, 2},
		{"another run", true, func(rec *Record) { rec.ID = "lab-20261226-99" }, 2},
		{"a handover", true, func(rec *Record) { rec.Handover = &Handover{To: "kubernetes://lab", At: time.Now().UTC()} }, 2},
		{"a node's state", true, func(rec *Record) { rec.Plan[0].Nodes["db-1"].State = Done }, 2},
		{"a later save", true, func(rec *Record) { rec.Updated = rec.Updated.Add(time.Second) }, 2},
		{"a write of the last saved record", false, func(rec *Record) {}, 2},
		{"a newer fence while the run takes its record over", true, newerFence, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testwait.Bubble(t, func(t *testing.T) {
				records := &MemoryStore{}
				var others string
				attempts := 0
				store := &scriptedStore{Store: records, onSave: confirming(func(number int, save saveFunc) (string, error) {
					switch attempts = number; number {
					case 1:
						if tc.lost {
							return loseAnswer(save)
						}
						return "", errDiskFull
					case tc.before:
						rewrite(t, records, tc.change)
						others = string(records.rec)
					}
					return save()
				})}
				start := time.Now()
				c, out, _, err := onTrial(t, t.Context(), store, nil)
				if !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "chalkctl config confirm db-1 keeps it") {
					t.Fatalf("err = %v\n%s", err, out)
				}
				if got := confirmations(c); got != 0 {
					t.Errorf("%d confirmations: %q", got, c.Events())
				}
				if took := time.Since(start); attempts != tc.before || took > 10*time.Second {
					t.Errorf("%d saves in %v, want %d at once", attempts, took, tc.before)
				}
				if string(records.rec) != others {
					t.Errorf("the other writer's record was replaced:\n%s, want\n%s", records.rec, others)
				}
			})
		})
	}
}

// unreadableStore is a MemoryStore whose next Loads fail, as many as failures says.
type unreadableStore struct {
	MemoryStore
	failures int
}

func (s *unreadableStore) Load(ctx context.Context) (*Record, string, error) {
	if s.failures > 0 {
		s.failures--
		return nil, "", errors.New("the record cannot be read")
	}
	return s.MemoryStore.Load(ctx)
}

// TestConfirmationWithAnUnreadableConflict proves that a confirmation goes on after a conflict whose
// record cannot be read, but asks the node only once the record was read and is the run's own. If it
// stays unreadable, the run tries until the trial's deadline.
func TestConfirmationWithAnUnreadableConflict(t *testing.T) {
	for _, tc := range []struct {
		name     string
		failures int
	}{{"once", 1}, {"always", 1000}} {
		t.Run(tc.name, func(t *testing.T) {
			testwait.Bubble(t, func(t *testing.T) {
				records := &unreadableStore{}
				store := &scriptedStore{Store: records, onSave: confirming(func(number int, save saveFunc) (string, error) {
					if number == 1 {
						records.failures = tc.failures
						return loseAnswer(save)
					}
					return save()
				})}
				start := time.Now()
				c, out, _, err := onTrial(t, t.Context(), store, nil)
				if tc.failures == 1 {
					if err != nil || confirmations(c) != 1 {
						t.Errorf("err = %v, events %q\n%s", err, c.Events(), out)
					}
					return
				}
				// The trial's end is followed by the run's final save, whose conflict is joined to err.
				rolledBack, ok := errors.AsType[*TrialRolledBackError](err)
				if !ok || errors.Is(rolledBack, ErrConflict) || !strings.Contains(rolledBack.Error(), "the record cannot be read") {
					t.Errorf("err = %v\n%s", err, out)
				}
				if took := time.Since(start); confirmations(c) != 0 || took < time.Minute {
					t.Errorf("%d confirmations, ended after %v", confirmations(c), took)
				}
			})
		})
	}
}

// TestConfirmationWithAStoreThatRepeatsEverySave proves that the run ends an attempt after a few
// saves if the store answers each of them with a conflict, and asks the node nothing.
func TestConfirmationWithAStoreThatRepeatsEverySave(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		attempts, saves := 0, 0
		var last time.Time
		store := &scriptedStore{Store: &MemoryStore{}, onSave: confirming(func(_ int, save saveFunc) (string, error) {
			if time.Since(last) > 100*time.Millisecond {
				attempts, saves = attempts+1, 0
			}
			if saves++; saves > 3 {
				t.Errorf("%d saves in attempt %d", saves, attempts)
			}
			last = time.Now()
			return saveTwice(save)
		})}
		c, out, _, err := onTrial(t, t.Context(), store, nil)
		if _, ok := errors.AsType[*TrialRolledBackError](err); !ok || confirmations(c) != 0 {
			t.Errorf("err = %v, events %q\n%s", err, c.Events(), out)
		}
		if attempts < 50 {
			t.Errorf("%d attempts, want them until the trial's deadline", attempts)
		}
	})
}

// silentStore is a MemoryStore that does not answer a save of a confirmation if hangs says so for
// its number. The save then ends with its context.
type silentStore struct {
	MemoryStore
	number int
	hangs  func(number int) bool
}

func (s *silentStore) Save(ctx context.Context, rec *Record, version string) (string, error) {
	if len(rec.Plan) > 0 && rec.Plan[0].Nodes["db-1"].State == Confirming {
		if s.number++; s.hangs(s.number) {
			<-ctx.Done()
			return "", ctx.Err()
		}
	}
	return s.MemoryStore.Save(ctx, rec, version)
}

// TestConfirmationAfterAHangingSave proves that a save without an answer ends after
// confirmSaveTimeout with the warning, and that the next attempt confirms the trial.
func TestConfirmationAfterAHangingSave(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		store := &silentStore{hangs: func(number int) bool { return number == 1 }}
		start := time.Now()
		c, out, _, err := onTrial(t, t.Context(), store, nil)
		if err != nil || confirmations(c) != 1 || len(saveWarnings(out)) != 1 {
			t.Errorf("err = %v, events %q\n%s", err, c.Events(), out)
		}
		if took := time.Since(start); took > 15*time.Second {
			t.Errorf("confirmed after %v", took)
		}
	})
}

// TestConfirmationNamesAHangingSave proves that the error names a save that did not answer within
// its limit, and not an older answer of the node. It also names a save that the trial's deadline cut
// off before the node was asked at all.
func TestConfirmationNamesAHangingSave(t *testing.T) {
	for _, tc := range []struct {
		name string
		// answers is the number of saves that succeed before the store stops answering, and shorter
		// is how much of the trial is over before the confirmation starts.
		answers int
		shorter time.Duration
	}{
		{"after an answer of the node", 1, 0},
		{"until the deadline", 0, 55 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testwait.Bubble(t, func(t *testing.T) {
				silent := &silentStore{hangs: func(number int) bool { return number > tc.answers }}
				store := &delayedStore{Store: silent, delay: func(state NodeState) time.Duration {
					if state == Trial {
						return tc.shorter
					}
					return 0
				}}
				c, out, _, err := onTrial(t, t.Context(), store, neverHealthy)
				if err == nil || !strings.Contains(err.Error(), "within its trial: save the run record: ") || strings.Contains(err.Error(), "not healthy") {
					t.Errorf("err = %v\n%s", err, out)
				}
				if confirmations(c) != 0 {
					t.Errorf("events %q", c.Events())
				}
			})
		})
	}
}

// delayedStore is a store that needs a while for each save after the run was planned, depending on
// the state that the record has for db-1. A save ends early with its context.
type delayedStore struct {
	Store
	delay func(state NodeState) time.Duration
}

func (s *delayedStore) Save(ctx context.Context, rec *Record, version string) (string, error) {
	if len(rec.Plan) > 0 && rec.Plan[0].Nodes["db-1"] != nil {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(s.delay(rec.Plan[0].Nodes["db-1"].State)):
		}
	}
	return s.Store.Save(ctx, rec, version)
}

// neverHealthy makes db-1 refuse every confirmation of its trial of a minute.
func neverHealthy(e *Engine) { unhealthyFrom(e, 0) }

// unhealthyFrom is neverHealthy, but the first confirmation gets its answer only that long before the
// trial's deadline, unless before is zero.
func unhealthyFrom(e *Engine, before time.Duration) {
	dial, dials := e.Dial, 0
	var deadline time.Time
	e.Dial = func(ctx context.Context, name string) (*client.Conn, error) {
		// The first connection delivers the config. Those after the deadline read how the trial ended.
		dials++
		if dials == 1 {
			deadline = time.Now().Add(time.Minute)
		}
		if dials == 1 || !time.Now().Before(deadline) {
			return dial(ctx, name)
		}
		if dials == 2 && before != 0 {
			time.Sleep(time.Until(deadline) - before)
		}
		return nil, errors.New("the node is not healthy: units failed: demo.service")
	}
}

// TestConfirmationNamesTheNode proves that the error names the node's last answer if the store works
// and only the trial's deadline cut off the last save. This is common, because the last attempt
// starts at the deadline.
func TestConfirmationNamesTheNode(t *testing.T) {
	check := func(t *testing.T, delay, before time.Duration) {
		testwait.Bubble(t, func(t *testing.T) {
			cut := false
			slow := &delayedStore{Store: &MemoryStore{}, delay: func(NodeState) time.Duration { return delay }}
			_, out, _, err := onTrial(t, t.Context(), &watchedStore{slow, &cut}, func(e *Engine) { unhealthyFrom(e, before) })
			if err == nil || !strings.HasSuffix(err.Error(), "within its trial: the node is not healthy: units failed: demo.service") {
				t.Errorf("a save of %v: err = %v\n%s", delay, err, out)
			}
			if len(saveWarnings(out)) != 0 {
				t.Errorf("a save of %v: warnings %q", delay, saveWarnings(out))
			}
			if before != 0 && !cut {
				t.Error("the deadline cut no save off")
			}
		})
	}
	t.Run("an attempt at the deadline", func(t *testing.T) {
		for delay := range 100 {
			check(t, time.Duration(delay)*time.Millisecond, 0)
		}
	})
	t.Run("a save just before the deadline", func(t *testing.T) {
		// The next attempt starts a poll interval after the answer, 10ms before the deadline.
		check(t, 30*time.Millisecond, time.Second+10*time.Millisecond)
	})
}

// watchedStore sets cut if a save ended with its context.
type watchedStore struct {
	*delayedStore
	cut *bool
}

func (s *watchedStore) Save(ctx context.Context, rec *Record, version string) (string, error) {
	saved, err := s.delayedStore.Save(ctx, rec, version)
	if errors.Is(err, context.DeadlineExceeded) {
		*s.cut = true
	}
	return saved, err
}

// TestStopEndsAHangingSave proves that a stop ends a save that does not answer at once, and leaves
// the trial open.
func TestStopEndsAHangingSave(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		ctx, stop := context.WithCancelCause(t.Context())
		defer stop(nil)
		stopped := errors.New("interrupted")
		store := &silentStore{hangs: func(number int) bool {
			if number == 1 {
				time.AfterFunc(time.Second, func() { stop(stopped) })
			}
			return number == 1
		}}
		start := time.Now()
		c, out, _, err := onTrial(t, ctx, store, nil)
		if !errors.Is(err, stopped) || !strings.Contains(err.Error(), "db-1 runs config v2 on trial until ") || confirmations(c) != 0 {
			t.Errorf("err = %v, events %q\n%s", err, c.Events(), out)
		}
		if took := time.Since(start); took != time.Second {
			t.Errorf("the run ended after %v", took)
		}
	})
}

// TestConfirmationStopsWithTheRun proves that failed saves are not repeated once the lease lapsed,
// a newer fence is known or the run was stopped. The node is then not asked to confirm, also if the
// store works again.
func TestConfirmationStopsWithTheRun(t *testing.T) {
	stopped := errors.New("interrupted")
	for _, tc := range []struct {
		name string
		end  func(e *Engine, lease *switchLease, stop context.CancelCauseFunc)
		want string
		is   error
	}{
		{"lapsed lease", func(_ *Engine, lease *switchLease, _ context.CancelCauseFunc) { lease.lapsed.Store(true) },
			"config v2 was not confirmed within its trial: the run's lease: it lapsed", nil},
		{"newer fence", func(e *Engine, _ *switchLease, _ context.CancelCauseFunc) {
			e.noteFenced(&TakenOverError{Node: "db-2", Accepted: RecordFence{Cluster: "lab", Generation: 9}})
		}, "db-1 runs config v2 on trial until ", ErrFenced},
		{"stop", func(_ *Engine, _ *switchLease, stop context.CancelCauseFunc) { stop(stopped) },
			"db-1 runs config v2 on trial until ", stopped},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testwait.Bubble(t, func(t *testing.T) {
				ctx, stop := context.WithCancelCause(t.Context())
				defer stop(nil)
				lease, attempts := &switchLease{}, 0
				var engine *Engine
				store := &scriptedStore{Store: &MemoryStore{}, onSave: confirming(func(number int, save saveFunc) (string, error) {
					// After the end, markFailed still saves the record, with the node's state as it was.
					switch attempts = number; number {
					case 1:
						return "", errDiskFull
					case 2:
						tc.end(engine, lease, stop)
						return "", errDiskFull
					}
					return save()
				})}
				start := time.Now()
				c, out, _, err := onTrial(t, ctx, store, func(e *Engine) { engine, e.Lease = e, lease })
				if err == nil || !strings.Contains(err.Error(), tc.want) || tc.is != nil && !errors.Is(err, tc.is) {
					t.Fatalf("err = %v\n%s", err, out)
				}
				if got := confirmations(c); got != 0 {
					t.Errorf("%d confirmations: %q", got, c.Events())
				}
				if took := time.Since(start); took > 10*time.Second {
					t.Errorf("the run ended after %v and %d saves", took, attempts)
				}
			})
		})
	}
}

// TestConfirmationChecksTheLeaseAfterTakingOver proves that the node is not asked to confirm if the
// lease lapses while the run takes over its own record.
func TestConfirmationChecksTheLeaseAfterTakingOver(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		lease := &switchLease{}
		store := &scriptedStore{Store: &MemoryStore{}, onSave: confirming(func(number int, save saveFunc) (string, error) {
			switch number {
			case 1:
				return loseAnswer(save)
			case 3:
				lease.lapsed.Store(true)
			}
			return save()
		})}
		c, out, _, err := onTrial(t, t.Context(), store, func(e *Engine) { e.Lease = lease })
		if err == nil || !strings.Contains(err.Error(), "the run's lease: it lapsed") || confirmations(c) != 0 {
			t.Errorf("err = %v, events %q\n%s", err, c.Events(), out)
		}
	})
}

// TestConfirmationSavesNothingAfterItsLease proves that the run does not replace its own record again
// if its lease lapsed or a newer fence became known during the save that conflicted. The next
// executor may be about to save its fence.
func TestConfirmationSavesNothingAfterItsLease(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  func(e *Engine, lease *switchLease)
		want string
	}{
		{"lapsed lease", func(_ *Engine, lease *switchLease) { lease.lapsed.Store(true) }, "the run's lease: it lapsed"},
		{"newer fence", func(e *Engine, _ *switchLease) {
			e.noteFenced(&TakenOverError{Node: "db-2", Accepted: RecordFence{Cluster: "lab", Generation: 9}})
		}, ErrFenced.Error()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testwait.Bubble(t, func(t *testing.T) {
				lease, records, attempts := &switchLease{}, &MemoryStore{}, 0
				var engine *Engine
				var stored string
				store := &scriptedStore{Store: records, onSave: confirming(func(number int, save saveFunc) (string, error) {
					switch attempts = number; number {
					case 1:
						return loseAnswer(save)
					case 2:
						tc.end(engine, lease)
						stored = string(records.rec)
					}
					return save()
				})}
				c, out, _, err := onTrial(t, t.Context(), store, func(e *Engine) { engine, e.Lease = e, lease })
				if err == nil || !strings.Contains(err.Error(), tc.want) || confirmations(c) != 0 {
					t.Errorf("err = %v, events %q\n%s", err, c.Events(), out)
				}
				if string(records.rec) != stored {
					t.Errorf("the run replaced its record in %d saves:\n%s, want\n%s", attempts, records.rec, stored)
				}
			})
		})
	}
}

// TestStopAfterALostAnswerIsRecorded proves that a stop during the save that conflicted does not keep
// the run from taking its own record over. Otherwise the record would still say that the run goes on.
func TestStopAfterALostAnswerIsRecorded(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		ctx, stop := context.WithCancelCause(t.Context())
		defer stop(nil)
		stopped, records := errors.New("interrupted"), &MemoryStore{}
		store := &scriptedStore{Store: records, onSave: confirming(func(number int, save saveFunc) (string, error) {
			switch number {
			case 1:
				return loseAnswer(save)
			case 2:
				stop(stopped)
			}
			return save()
		})}
		c, out, _, err := onTrial(t, ctx, store, nil)
		if !errors.Is(err, stopped) || errors.Is(err, ErrConflict) || confirmations(c) != 0 {
			t.Errorf("err = %v, events %q\n%s", err, c.Events(), out)
		}
		if saved, _, err := records.Load(t.Context()); err != nil || saved.State != Stopped {
			t.Errorf("the record says %+v, %v", saved, err)
		}
	})
}

// TestParallelConfirmationsShareALostAnswer proves that nodes that confirm at the same time all
// continue after a lost answer. They save the same record, so one node's save can conflict with the
// lost save of another.
func TestParallelConfirmationsShareALostAnswer(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		c, e, out := acmeLab(t, acmeDescriptor(t, ""), acmeNodes(3, "")...)
		lose := false
		e.Store = &scriptedStore{Store: &MemoryStore{}, onSave: func(_ NodeState, save saveFunc) (string, error) {
			if lose {
				lose = false
				return loseAnswer(save)
			}
			return save()
		}}
		names := c.Cluster().NodeNames()
		rec, err := e.Plan(t.Context(), Request{Kind: KindDeliver, Nodes: names, Named: names, All: names, Try: time.Minute, NoConfirm: true})
		if err != nil {
			t.Fatal(err)
		}
		ctx, _, err := e.Start(t.Context(), rec)
		if err != nil {
			t.Fatal(err)
		}
		if err := e.Run(ctx); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		lose = true
		errs := make([]error, len(names))
		var wg sync.WaitGroup
		for i, name := range names {
			wg.Go(func() { errs[i] = e.ConfirmTrial(ctx, name, "v2", "v1", time.Now().Add(30*time.Second), false) })
		}
		wg.Wait()
		if err := errors.Join(errs...); err != nil || lose {
			t.Errorf("%v\n%s", err, out)
		}
		for _, name := range names {
			if !slices.Contains(c.Events(), "confirm "+name) {
				t.Errorf("%s was not confirmed: %q", name, c.Events())
			}
		}
	})
}

// TestKeptForm proves which changes of a stored record keptForm allows. A store may cut times to
// seconds and rewrite free text. Any other change gives another form.
func TestKeptForm(t *testing.T) {
	now := time.Date(2026, 12, 26, 10, 0, 0, 987654321, time.UTC)
	record := func() *Record {
		return &Record{APIVersion: APIVersion, ID: "lab-20261226-3", Cluster: "lab", Kind: KindDeliver, State: Running,
			Fence: RecordFence{Cluster: "lab", Generation: 3, Executor: "test"}, Started: now, Updated: now,
			Reason: "reason", Degraded: "degraded", Open: []string{"open"}, Trail: TrailSummary{Last: "last", Entries: 4},
			Health:   &HealthObservation{Result: "Degraded", Reason: "reason", Message: "message", Since: now},
			Handover: &Handover{From: "kubernetes://lab", At: now}, Resumes: []Resumed{{At: now}},
			Plan: []Stage{{Stage: "deliver", Nodes: map[string]*NodeRecord{"db-1": {State: Confirming, Dispatched: now,
				Error: "error", Trial: &TrialRecord{Version: "v2", Previous: "v1", Deadline: now}}}}}}
	}
	form := func(rec *Record) string {
		t.Helper()
		kept, err := keptForm(rec)
		if err != nil {
			t.Fatal(err)
		}
		return kept
	}
	want := form(record())

	kept, second := record(), now.Truncate(time.Second)
	node := kept.Plan[0].Nodes["db-1"]
	for _, at := range []*time.Time{&kept.Started, &kept.Updated, &kept.Health.Since, &kept.Handover.At, &kept.Resumes[0].At, &node.Dispatched, &node.Trial.Deadline} {
		*at = second.In(time.FixedZone("", 3600))
	}
	for _, text := range []*string{&kept.Reason, &kept.Degraded, &kept.Open[0], &kept.Trail.Last, &kept.Health.Reason, &kept.Health.Message, &node.Error} {
		*text = "<redacted>"
	}
	if form(kept) != want {
		t.Error("a store that cuts times to seconds and redacts free text changes the form")
	}

	for name, change := range map[string]func(rec *Record){
		"updated":    func(rec *Record) { rec.Updated = now.Add(time.Second) },
		"generation": func(rec *Record) { rec.Fence.Generation++ },
		"executor":   func(rec *Record) { rec.Fence.Executor = "other" },
		"run":        func(rec *Record) { rec.ID = "other" },
		"handover":   func(rec *Record) { rec.Handover = nil },
		"dispatched": func(rec *Record) { rec.Plan[0].Nodes["db-1"].Dispatched = now.Add(time.Second) },
		"entries":    func(rec *Record) { rec.Trail.Entries++ },
		"open":       func(rec *Record) { rec.Open = append(rec.Open, "more") },
	} {
		changed := record()
		change(changed)
		if form(changed) == want {
			t.Errorf("another %s has the same form", name)
		}
	}

	before, _ := json.Marshal(record())
	unchanged := record()
	form(unchanged)
	if after, _ := json.Marshal(unchanged); string(after) != string(before) {
		t.Errorf("keptForm changed the record:\n%s, want\n%s", after, before)
	}
	if kept, err := keptForm(&Record{APIVersion: "other"}); err == nil {
		t.Errorf("a record that cannot be written has the form %q", kept)
	}
}
