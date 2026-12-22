package schedulerapi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"sync"

	"github.com/desain-gratis/common/delivery/scheduler-api/statemachine"
	entity "github.com/desain-gratis/common/types/entity/scheduler"
	"github.com/magicaltux/ringbuf"
	"gopkg.in/natefinch/lumberjack.v2"
)

type QueueLogger func(id string) (string, *slog.Logger)

type queueManager struct {
	raftClient chan StateMachineClient

	queueByID     map[string]*queueState
	queueByIDLock *sync.RWMutex

	logDir      string
	logProducer func(logger *slog.Logger) // or factory

	wg *sync.WaitGroup
}

type queueState struct {
	logBuf     *ringbuf.Writer
	queue      chan *TaskExecutionRuntime
	fn         Executor
	ngoroutine int
	id         string
	log        *slog.Logger
	qeueueType queueType
}

type queueType string

const (
	queueTypeBounded   queueType = "bounded"
	queueTypeUnbounded queueType = "unbounded"
)

func (q *queueManager) GetAll() map[string]*entity.Queue {
	queueCp := make(map[string]*entity.Queue)
	func() {
		q.queueByIDLock.Lock()
		defer q.queueByIDLock.Unlock()
		for key := range q.queueByID {
			queueCp[key] = &entity.Queue{
				ID: key,
				// todo: other field
			}
		}
	}()

	return queueCp
}

type Executor func(ctx context.Context, input any) (any, error)

// AddFunction is a convenience function
func (q *queueManager) AddFunction(ctx context.Context, id string, ngoroutine int, fn Executor) *queueManager {
	if ngoroutine <= 0 {
		ngoroutine = 1
	}

	queue := make(chan *TaskExecutionRuntime)

	logBuf, err := ringbuf.New(10 * 1024 * 1024) // 1MB ring buffer for logs
	if err != nil {
		// TODO
		return nil
	}

	reada := logBuf.BlockingReader()
	llogger := &lumberjack.Logger{
		Filename: q.logDir + "/" + id + "/log.log", // todo: proper path handling
	}

	lok := slog.New(slog.NewJSONHandler(logBuf, nil))

	if q.logProducer != nil {
		// so user can inject with various attribute
		q.logProducer(lok)
	}

	// File writer of the ring buffer
	go func() {
		defer reada.Close()
		defer llogger.Close()

		for {
			// TODO: not use Copy / split to check context done
			_, err := io.Copy(llogger, reada)
			if err != nil {
				if errors.Is(err, io.EOF) {
					break
				}
				return
			}
		}
	}()

	// Register by ID
	func() {
		q.queueByIDLock.Lock()
		defer q.queueByIDLock.Unlock()
		q.queueByID[id] = &queueState{
			queue:      queue,
			logBuf:     logBuf,
			fn:         fn,
			qeueueType: queueTypeBounded,
			ngoroutine: ngoroutine,
			id:         id,
			log:        lok,
		}
	}()

	return q
}

func (q *queueManager) AddUnboundedFunction(ctx context.Context, id string, fn Executor) *queueManager {
	queue := make(chan *TaskExecutionRuntime)

	logBuf, err := ringbuf.New(10 * 1024 * 1024) // 1MB ring buffer for logs
	if err != nil {
		// TODO
		return nil
	}

	reada := logBuf.BlockingReader()
	llogger := &lumberjack.Logger{
		Filename: q.logDir + "/" + id + "/log.log", // todo: proper path handling
	}

	lok := slog.New(slog.NewJSONHandler(logBuf, nil))

	if q.logProducer != nil {
		// so user can inject with various attribute
		q.logProducer(lok)
	}

	// File writer of the ring buffer
	go func() {
		defer reada.Close()
		defer llogger.Close()

		for {
			// TODO: not use Copy / split to check context done
			_, err := io.Copy(llogger, reada)
			if err != nil {
				if errors.Is(err, io.EOF) {
					break
				}
				return
			}
		}
	}()

	// Register by ID
	func() {
		q.queueByIDLock.Lock()
		defer q.queueByIDLock.Unlock()
		q.queueByID[id] = &queueState{
			queue:      queue,
			logBuf:     logBuf,
			fn:         fn,
			qeueueType: queueTypeUnbounded,
			// ngoroutine: ngoroutine,
			id:  id,
			log: lok,
		}
	}()

	return q
}

func (q *queueManager) WithLogProducer(logProducer func(logger *slog.Logger)) *queueManager {
	q.logProducer = logProducer
	return q
}

func (q *queueManager) start(ctx context.Context, client *statemachine.Client) error {
	func() {
		q.queueByIDLock.Lock()
		defer q.queueByIDLock.Unlock()
		for _, queue := range q.queueByID {

			fnWithHarness := taskFunctionHarness(ctx, queue.fn, queue.log, client)
			if queue.qeueueType == queueTypeUnbounded {
				q.wg.Go(func() {
					for task := range queue.queue {
						if ctx.Err() != nil {
							break
						}

						go func() {
							fnWithHarness(task)
							task.Cancel(nil)
						}()
					}
				})

				continue
			}

			// bounded
			for range queue.ngoroutine {
				q.wg.Go(func() {

					for task := range queue.queue {
						if ctx.Err() != nil {
							break
						}

						fnWithHarness(task)
						task.Cancel(nil)
					}
				})
			}
		}
	}()

	return nil
}

func (q *queueManager) close(ctx context.Context) error {
	log.Println("scheduler-api queue: draining the queue")
	func() {
		q.queueByIDLock.Lock()
		defer q.queueByIDLock.Unlock()
		for _, i := range q.queueByID {
			i.log.Info(fmt.Sprintf("worker: draining queue=%v", i.id))
			close(i.queue)
		}
	}()

	q.wg.Wait()
	log.Println("scheduler-api queue: queue drained")

	// close the log file
	// func() {
	// 	q.queueByIDLock.Lock()
	// 	defer q.queueByIDLock.Unlock()
	// 	for id, i := range q.queueByID {
	// 		i.log.Info(fmt.Sprintf("worker: queue=%v drained", id))
	// 		i.logBuf.Close()
	// 	}
	// }()

	return nil
}
