package schedulerapi

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"strconv"
	"sync"
	"time"

	"github.com/desain-gratis/common/delivery/mycontent-api/mycontent"
	mycontent_base "github.com/desain-gratis/common/delivery/mycontent-api/mycontent/base"
	content_chdb "github.com/desain-gratis/common/delivery/mycontent-api/storage/content/chdb"
	"github.com/desain-gratis/common/delivery/scheduler-api/statemachine"
	"github.com/desain-gratis/common/lib/notifier"
	notifier_api "github.com/desain-gratis/common/lib/notifier/api"
	notifier_impl "github.com/desain-gratis/common/lib/notifier/impl"
	runneretcd "github.com/desain-gratis/common/lib/raft/runner-etcd"
	entity "github.com/desain-gratis/common/types/entity/scheduler"
)

type StateMachineClient interface {
	ID() uint64
	Propose(ctx context.Context, request any) (any, error)
	Subscribe(ctx context.Context) (notifier.Subscription, error)
}

type replicatedScheduler struct {
	namespace string

	// List of worker / node
	WorkerUsecase mycontent.Usecase[*entity.Worker]

	// Recurring task definition store
	RecurringTaskUsecase mycontent.Usecase[*entity.RecurringTask]

	// Task execution store
	TaskExecutionUsecase mycontent.Usecase[*entity.TaskExecution]
	taskExecutionUsecase statemachine.TaskExecutionUsecase // base

	// Integrations
	StateMachine      *statemachine.RaftStorage
	StateMachineEvent notifier.Topic

	// Worker handles node specific job
	worker *worker

	// todo: maybe put in worker
	ctx    context.Context // base context
	cancel context.CancelCauseFunc

	config *Config

	// raft handler
	raftwrapper *runneretcd.RaftWrapper
	client      *statemachine.Client

	meta *entity.Worker
}

type Config struct {
	Host string `json:"host"`

	// Log URL to allow access to the log
	LogUrl string `json:"log_url"`

	// Log URL to allow access to the log tail / live tail
	LogTailUrl string `json:"log_tail_url"`

	// Other config such as region.. etc..
}

// NewReplicatedScheduler creates new replicated scheduler that run on top of etcd-io/raft
//
// scheduler := NewReplicatedScheduler(...)
// raftClient, _ ... := runneretcd.InitWithConfig(scheduler.Raft ...)
//
// scheduler.StartWorker(ctx, raftClient)
//
// raftClient.Start(ctx, scheduler.OnBecomingLeader)
//
// handler := scheduler.HttpHandler(raftClient)
//
// ...
func NewReplicatedScheduler(ctx context.Context, namespace string, conn *sql.DB, config *Config) (*replicatedScheduler, error) {
	// worker registry
	workerStorage, err := content_chdb.New(ctx, conn, statemachine.TableWorker, 0)
	if err != nil {
		return nil, fmt.Errorf("scheduler-api: failed to load worker storage err=%w", err)
	}

	// base recurring task storage
	recurringTaskStorage, err := content_chdb.New(ctx, conn, statemachine.TableRecurringTask, 0)
	if err != nil {
		return nil, fmt.Errorf("scheduler-api: failed to load recurring task storage err=%w", err)
	}

	// for easy access in the code
	workerStorageUsecase := mycontent_base.New[*entity.Worker](workerStorage)
	recurringTaskStorageUsecase := mycontent_base.New[*entity.RecurringTask](recurringTaskStorage)

	// custom task execution storage
	// and execute initialize
	taskExecStorage := statemachine.NewClickhouseTaskExecutionStorage(conn)
	err = taskExecStorage.Init(ctx)
	if err != nil {
		return nil, fmt.Errorf("scheduler-api: failed to load task execution storage err=%w", err)
	}

	worker := newWorker(
		namespace,
		workerStorageUsecase,
		recurringTaskStorageUsecase,
		taskExecStorage,
	)

	topic := notifier_impl.NewStandardTopic()

	// the replicated state machine
	// any storage mutations happened here
	storageStateMachine := statemachine.NewRaftApp(
		namespace,
		topic,
		workerStorageUsecase,
		recurringTaskStorageUsecase,
		taskExecStorage,
	)

	// todo: make storage read only for user
	return &replicatedScheduler{
		namespace:            namespace,
		worker:               worker,
		WorkerUsecase:        workerStorageUsecase,
		RecurringTaskUsecase: recurringTaskStorageUsecase,
		TaskExecutionUsecase: taskExecStorage.DGCompat(),
		taskExecutionUsecase: taskExecStorage,
		StateMachine:         storageStateMachine,
		StateMachineEvent:    topic,
		config:               config,
	}, nil
}

func (w *replicatedScheduler) Start(raftwrapper *runneretcd.RaftWrapper, queue *queueManager) error {
	log.Println("scheduler-api: starting the raft")

	// Start the raft engine
	err := raftwrapper.Start(w.OnBecomingRaftLeader)
	if err != nil {
		return fmt.Errorf("scheduler-api: failed to start raft wrapper err=%w", err)
	}

	// Get the client to communicate with the state machine
	client := statemachine.NewClient(raftwrapper)

	w.raftwrapper = raftwrapper
	w.client = client
	w.worker.queue = queue

	ctx, cancel := context.WithCancelCause(context.Background())
	w.ctx = ctx
	w.cancel = cancel

	// Load all local task in to memory and start the worker goroutine

	// meta
	wdata := &entity.Worker{
		Ns:          w.namespace,
		Id:          strconv.FormatUint(client.ID(), 10),
		IdInt:       client.ID(),
		Queue:       w.worker.queue.GetAll(),
		PublishedAt: time.Now(),
	}
	if w.config != nil {
		wdata.LogUrl = w.config.LogUrl
		wdata.Host = w.config.Host
	}

	w.meta = wdata

	log.Println("scheduler-api: start the worker")

	// todo: maybe in one go with above update availability, we also subscribe
	err = w.worker.start(ctx, client)
	if err != nil {
		return err
	}

	log.Println("scheduler-api: update availability")

	// Also tells that this worker is ready to receive task
	_, err = client.Propose(ctx, statemachine.UpdateAvailability(wdata))
	if err != nil {
		return err
	}

	return nil
}

// HttpHandler pre-made HTTPHandler to interact with the scheduler
func (w *replicatedScheduler) HttpHandler(raftWrapper *runneretcd.RaftWrapper) *httpAPI {
	client := statemachine.NewClient(raftWrapper)

	eventsApi := notifier_api.NewTopicAPI(w.StateMachineEvent)

	return &httpAPI{
		raftClient: client,
		tes:        w.taskExecutionUsecase,
		worker:     w.worker,
		ctx:        w.ctx,
		eventsApi:  eventsApi,
	}
}

// todo: provide good default
func QueueBuilder(logDir string) *queueManager {
	queue := &queueManager{
		queueByID:     make(map[string]*queueState),
		queueByIDLock: &sync.RWMutex{},
		logDir:        logDir,
		wg:            &sync.WaitGroup{},
	}

	return queue
}

// Called everytime becoming raft leader
// Context will be cancelled when stepping down from raft leader
func (w *replicatedScheduler) OnBecomingRaftLeader(ctx context.Context, term uint64, leaderID uint64) error {
	log.Printf("scheduler-api leader: becoming leader at term=%v id=%v", term, leaderID)

	ticker := time.NewTicker(5 * time.Second) // todo: maybe separate health tick & task execution tick

	timers := make(map[string]*time.Timer)
	timersLock := &sync.RWMutex{}

	// Guarantees that we can get the latest state, and all incoming message after that

	// Get client from context, instead from init value somewhere
	rc := runneretcd.GetRaftWrapper(ctx)
	client := statemachine.NewClient(rc)

	subscription, err := client.Subscribe(ctx)
	if err != nil {
		log.Printf("scheduler-api leader: failed to subscribe to state machine term=%v err=%v id=%v", term, err, leaderID)
		return err
	}

	ls := leader{
		worker:     w.worker,
		client:     client,
		timersLock: timersLock,
		timers:     timers,
		id:         leaderID,
		term:       term,
		raftNode:   rc.Node(),

		// keep track of node health
		node:                  make(map[uint64]*entity.Node),
		healthyDurationWithin: 10 * time.Second,

		ticker:       ticker,
		subscription: subscription,

		workers:         make(map[uint64]*workerStatus),
		preferredWorker: 0,
	}

	log.Printf("scheduler-api leader: starting the main leader goroutine term=%v id=%v", term, leaderID)

	t := time.Now()
	go func(term, leaderID uint64) {
		defer ticker.Stop()
		ls.Handler(ctx, term, leaderID, t)
	}(term, leaderID)

	return nil
}

// Shutdown: include raft shutdown, so no need to call the raft shutdown
func (w *replicatedScheduler) Shutdown(ctx context.Context) error {
	// close the worker: stop listenning for any new update
	log.Println("scheduler-api: closing worker")
	w.worker.close(ctx)

	// Also tells that this worker is ready to receive task
	err := w.client.ProposeAsync(ctx, statemachine.NotifyShutdown(w.meta))
	if err != nil {
		return err
	}

	// todo:
	log.Println("scheduler-api: closing tail log server")
	w.cancel(ErrWorkerInterrupted)

	log.Println("scheduler-api: closing raft")
	if err := w.raftwrapper.Shutdown(ctx); err != nil {
		return err
	}

	return nil
}
