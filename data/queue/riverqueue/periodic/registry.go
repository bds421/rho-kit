package periodic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivertype"
)

const periodicWorkers = 2

// Task is a run of a periodic task.
type Task func(ctx context.Context) error

// Periodic declares a task that runs every interval, for a module to hand
// its tasks to the registry.
type Periodic struct {
	Name  string
	Every time.Duration
	Task  Task
}

// Options configure a registry.
type Options struct {
	// Schema is the Postgres schema River's tables are in, created by
	// [Migrate].
	Schema string
	// MaxAttempts is River's default for jobs of the workers [AddWorker]
	// registers.
	MaxAttempts int
	// PeriodicAttempts is how often a tick's run is tried: 1 leaves a
	// failed run to the next tick; more tries it again with River's
	// backoff, past a restart of a dependency, while its retry still keeps
	// the next tick from queueing a second run. A run asked for on demand
	// ([RunTask]) runs once, since it may not repeat what it did.
	PeriodicAttempts int
	// OrgContext scopes a per-organization run to its organization; nil
	// runs it unscoped.
	OrgContext func(ctx context.Context, orgID string) (context.Context, error)
	// Middleware runs around every job the registry's clients work: the
	// service's own workers' and the tasks' runs (River's Config.Middleware).
	// A service that lets several parts register on one registry holds back
	// a part's work there, by the job's queue or task ([TaskOf]) and the
	// names the part registered ([Registry.Queues], [Registry.Tasks]).
	Middleware []rivertype.Middleware
}

// Registry holds a service's tasks and the River configuration that runs
// them.
type Registry struct {
	opts     Options
	workers  *river.Workers
	queues   map[string]river.QueueConfig
	tasks    map[string]Task
	orgTasks map[string]OrgTask
	periodic []*river.PeriodicJob
	timeouts map[string]time.Duration
	longest  time.Duration
	logger   *slog.Logger
}

// New makes a registry; o.Schema and o.MaxAttempts are required,
// o.PeriodicAttempts defaults to 1.
func New(o Options) *Registry {
	if o.Schema == "" || o.MaxAttempts < 1 {
		panic("periodic: Options need a Schema and MaxAttempts")
	}
	if o.PeriodicAttempts < 1 {
		o.PeriodicAttempts = 1
	}
	r := &Registry{
		opts:     o,
		workers:  river.NewWorkers(),
		queues:   map[string]river.QueueConfig{river.QueueDefault: {MaxWorkers: periodicWorkers}},
		tasks:    map[string]Task{},
		orgTasks: map[string]OrgTask{},
		timeouts: map[string]time.Duration{},
		longest:  river.JobTimeoutDefault,
	}
	river.AddWorker[periodicArgs](r.workers, periodicWorker{r: r})
	river.AddWorker[orgArgs](r.workers, orgWorker{r: r})
	return r
}

// Queue adds a queue for a service's own workers.
func (r *Registry) Queue(name string, maxWorkers int) {
	r.queues[name] = river.QueueConfig{MaxWorkers: maxWorkers}
}

// AddWorker adds a service's own job kind. The worker's Timeout (asked with
// an empty job: it names a constant) counts for the stuck-job rescue, so a
// job running within its time is never run twice.
func AddWorker[T river.JobArgs](r *Registry, w river.Worker[T]) {
	river.AddWorker(r.workers, w)
	r.runs(w.Timeout(&river.Job[T]{JobRow: &rivertype.JobRow{}}))
}

// Every runs task every interval, and once at start.
func (r *Registry) Every(name string, interval time.Duration, task Task) {
	r.tasks[name] = task
	opts := tick(r.opts.PeriodicAttempts)
	r.periodic = append(r.periodic, river.NewPeriodicJob(
		river.PeriodicInterval(interval),
		func() (river.JobArgs, *river.InsertOpts) { return periodicArgs{Name: name}, &opts },
		&river.PeriodicJobOpts{RunOnStart: true},
	))
}

// Add registers each declared task.
func (r *Registry) Add(tasks ...Periodic) {
	for _, p := range tasks {
		r.Every(p.Name, p.Every, p.Task)
	}
}

// Task registers a task that runs only when asked for ([RunTask]).
func (r *Registry) Task(name string, task Task) {
	r.tasks[name] = task
}

// Client is a River client that works the registered tasks and the
// service's own workers, in the default queue and the queues added with
// [Registry.Queue]. It takes part in leader election: the leader runs the
// periodic tasks.
func (r *Registry) Client(pool *pgxpool.Pool, logger *slog.Logger) (*river.Client[pgx.Tx], error) {
	return river.NewClient(riverpgxv5.New(pool), r.workConfig(logger))
}

// QueueClient is a River client for a second role that works only the
// queues added with [Registry.Queue], on the same schema as the role that
// runs the periodic tasks. It never becomes leader, so it runs no periodic
// task and none of River's maintenance, which the [Registry.Client] role's
// leader does; it does not work the default queue, where the periodic and
// per-organization runs wait; and it fetches only the kinds this registry
// has workers for, so a job of a kind only another role works stays for
// that role. Tasks registered with [Registry.Every] are not run by it.
func (r *Registry) QueueClient(pool *pgxpool.Pool, logger *slog.Logger) (*river.Client[pgx.Tx], error) {
	c, err := r.queueConfig(logger)
	if err != nil {
		return nil, err
	}
	return river.NewClient(riverpgxv5.New(pool), c)
}

// InsertOnly is a River client that enqueues jobs without working them,
// for roles that leave the work to a worker role. It inserts a kind no
// worker of this registry works (River's SkipUnknownJobCheck): the worker
// role registers it.
func (r *Registry) InsertOnly(pool *pgxpool.Pool, logger *slog.Logger) (*river.Client[pgx.Tx], error) {
	c := r.config(logger)
	c.SkipUnknownJobCheck = true
	return river.NewClient(riverpgxv5.New(pool), c)
}

// config is River's configuration of either client. River's nightly
// reindexer stays off: REINDEX needs the owner of River's tables, which a
// service's least-privilege job login is not.
func (r *Registry) config(logger *slog.Logger) *river.Config {
	r.logger = logger
	return &river.Config{
		Schema:            r.opts.Schema,
		Workers:           r.workers,
		MaxAttempts:       r.opts.MaxAttempts,
		Logger:            logger,
		ReindexerSchedule: river.NeverSchedule(),
		Middleware:        r.opts.Middleware,
	}
}

func (r *Registry) workConfig(logger *slog.Logger) *river.Config {
	c := r.config(logger)
	c.Queues = r.queues
	c.PeriodicJobs = r.periodic
	c.RescueStuckJobsAfter = r.rescueAfter()
	return c
}

// ErrNoQueue is returned for a [Registry.QueueClient] of a registry
// without a queue of its own.
var ErrNoQueue = errors.New("periodic: a queue client needs a queue added with Queue")

func (r *Registry) queueConfig(logger *slog.Logger) (*river.Config, error) {
	queues := maps.Clone(r.queues)
	delete(queues, river.QueueDefault)
	if len(queues) == 0 {
		return nil, ErrNoQueue
	}
	c := r.config(logger)
	c.Queues = queues
	c.LeaderElectionDisabled = true
	c.FetchOnlyKnownKinds = true
	c.RescueStuckJobsAfter = r.rescueAfter()
	return c, nil
}

func (r *Registry) runTask(ctx context.Context, job *river.Job[periodicArgs]) error {
	task, ok := r.tasks[job.Args.Name]
	if !ok {
		return river.JobCancel(fmt.Errorf("periodic: unknown task %q", job.Args.Name))
	}
	return task(ctx)
}

// RunTask asks for one run of a registered task now, unless one already
// waits; any client of the schema may ask, an insert-only one too.
func RunTask(ctx context.Context, client *river.Client[pgx.Tx], name string) error {
	_, err := client.Insert(ctx, periodicArgs{Name: name}, nil)
	return err
}

type periodicArgs struct {
	Name string `json:"name"`
}

func (periodicArgs) Kind() string { return "rho.periodic" }

// A run on demand runs once; a tick's attempts are set where it is inserted.
func (periodicArgs) InsertOpts() river.InsertOpts { return tick(1) }

func tick(attempts int) river.InsertOpts {
	return river.InsertOpts{MaxAttempts: attempts, UniqueOpts: UniqueWhileWaiting()}
}

// waiting are the states in which a job blocks another with the same
// arguments.
var waiting = []rivertype.JobState{
	rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRunning,
	rivertype.JobStateRetryable, rivertype.JobStateScheduled,
}

// UniqueWhileWaiting lets one job with the same arguments wait or run at a
// time; a finished one blocks no later job.
func UniqueWhileWaiting() river.UniqueOpts {
	return river.UniqueOpts{ByArgs: true, ByState: waiting}
}

// Queues are the names of the queues added with [Registry.Queue], sorted;
// River's default queue, where the tasks' runs wait, is not one of them.
func (r *Registry) Queues() []string {
	return slices.DeleteFunc(slices.Sorted(maps.Keys(r.queues)), func(q string) bool { return q == river.QueueDefault })
}

// Tasks are the names of the tasks registered with [Registry.Every],
// [Registry.Add] and [Registry.Task], sorted.
func (r *Registry) Tasks() []string { return slices.Sorted(maps.Keys(r.tasks)) }

// TaskOf is the name of the task a job runs, a tick's or one asked for
// with [RunTask]; false for any other job, and for a run whose arguments
// do not decode.
func TaskOf(job *rivertype.JobRow) (string, bool) {
	if job == nil || job.Kind != (periodicArgs{}).Kind() {
		return "", false
	}
	var args periodicArgs
	if err := json.Unmarshal(job.EncodedArgs, &args); err != nil || args.Name == "" {
		return "", false
	}
	return args.Name, true
}
