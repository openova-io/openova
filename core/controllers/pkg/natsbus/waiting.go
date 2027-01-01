package natsbus

import (
	"context"
	"log/slog"
	"time"

	"k8s.io/client-go/util/workqueue"
)

// Subscription is one durable consumer of a program that waits for the bus.
type Subscription struct {
	Subject string
	Durable string
	Handler Handler
	Options SubscribeOptions
}

// NewWaitingSubscriber is Connect for a program that may start before the
// broker: it returns while the broker is away and goes on dialing it.
func NewWaitingSubscriber(url string) (*Subscriber, error) {
	return newSubscriber(url, true)
}

// retryLimit is the longest pause before a subscription that could not start
// is tried again; the first pause is one second.
const retryLimit = 30 * time.Second

// Run starts every subscription, each as soon as the broker and the stream are
// there, and returns when ctx ends. A subscription that cannot start does not
// hold another one.
func (s *Subscriber) Run(ctx context.Context, subscriptions ...Subscription) {
	queue := workqueue.NewTypedRateLimitingQueue(
		workqueue.NewTypedItemExponentialFailureRateLimiter[int](time.Second, retryLimit))
	defer context.AfterFunc(ctx, queue.ShutDown)()
	for i := range subscriptions {
		queue.Add(i)
	}
	for {
		i, down := queue.Get()
		if down {
			return
		}
		sub := subscriptions[i]
		if err := s.Subscribe(ctx, sub.Subject, sub.Durable, sub.Handler, sub.Options); err != nil {
			if ctx.Err() == nil {
				slog.Warn("natsbus: not subscribed yet; trying again", "subject", sub.Subject, "durable", sub.Durable, "error", err)
			}
			queue.AddRateLimited(i)
		} else {
			queue.Forget(i)
		}
		queue.Done(i)
	}
}
