package impl

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strconv"
	"sync"

	"github.com/rs/zerolog/log"

	"github.com/desain-gratis/common/lib/notifier"
)

var _ notifier.Topic = &standardTopic{}
var _ notifier.Metric = &standardTopic{}

// topic
type standardTopic struct {
	listener map[uint64]notifier.Subscription
	lock     *sync.RWMutex
}

var (
	ErrNotFound   = errors.New("not found")
	ErrInvalidKey = errors.New("invalid key")
)

// NewTopic create a new topic with create subscription function
func NewStandardTopic() *standardTopic {
	return &standardTopic{
		listener: make(map[uint64]notifier.Subscription),
		lock:     &sync.RWMutex{},
	}
}

func getKey(uid uint64) string {
	idstr := strconv.FormatUint(uid, 10)
	return idstr
}

// TODO: maybe add appCtx as well
func (s *standardTopic) Subscribe(ctx context.Context, csf notifier.CreateSubscription) (notifier.Subscription, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	id := rand.Uint64()

	subs := csf(ctx, getKey(id))

	s.lock.Lock()
	s.listener[id] = subs
	s.lock.Unlock()

	go func(id uint64) {
		// the subscription closed explicitly.
		// for context, let each subscriber implementation handle it.
		// TODO: evaluate, analyze, whose responsibility is the context management
		<-subs.Done()

		s.lock.Lock()
		delete(s.listener, id)
		s.lock.Unlock()
	}(id)

	return subs, nil
}

func (s *standardTopic) GetSubscription(id string) (notifier.Subscription, error) {
	iduint, err := strconv.ParseUint(id, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("%w: currently only support uint64 for subscription key", ErrInvalidKey)
	}

	s.lock.RLock()
	defer s.lock.RUnlock()

	l, ok := s.listener[iduint]
	if !ok {
		return nil, ErrNotFound
	}

	return l, nil
}

func (s *standardTopic) RemoveSubscription(id string) error {
	iduint, err := strconv.ParseUint(id, 10, 64)
	if err != nil {
		return ErrInvalidKey
	}

	s.lock.Lock()
	defer s.lock.Unlock()

	delete(s.listener, iduint)

	return nil
}

func (s *standardTopic) Broadcast(ctx context.Context, message any) error {
	listeners := make([]notifier.Subscription, 0, len(s.listener))

	func() {
		s.lock.RLock()
		defer s.lock.RUnlock()

		for _, listener := range s.listener {
			listeners = append(listeners, listener)
		}
	}()

	for _, listener := range listeners {
		err := listener.Publish(message)
		if errors.Is(err, ErrNotStarted) || errors.Is(err, ErrClosed) {
			// expected errors
			continue
		}
		if err != nil {
			log.Err(err).Msgf("error during broadcast.. msg: %v", message)
		}
	}

	return nil
}

// Metric to support metrics query
func (s *standardTopic) GetMetric() any {
	var subscriberCount int
	func() {
		s.lock.RLock()
		defer s.lock.RUnlock()
		subscriberCount = len(s.listener)
	}()

	return map[string]any{
		"n_subscription": subscriberCount,
		"type":           "standard_topic",
	}
}
