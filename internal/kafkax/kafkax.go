// Package kafkax wraps franz-go for the driver-locations topic (Redpanda
// speaks the Kafka API).
package kafkax

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
)

const TopicDriverLocations = "driver-locations"

type Producer struct {
	cl     *kgo.Client
	topic  string
	OnErr  func(error)
	OnDrop func()
}

func NewProducer(brokers []string, topic string, maxBuffered int) (*Producer, error) {
	cl, err := kgo.NewClient(
		kgo.SeedBrokers(brokers...),
		kgo.DefaultProduceTopic(topic),
		kgo.AllowAutoTopicCreation(),
		kgo.ProducerLinger(20*time.Millisecond),
		kgo.MaxBufferedRecords(maxBuffered),
		kgo.RecordRetries(3),
	)
	if err != nil {
		return nil, err
	}
	return &Producer{cl: cl, topic: topic}, nil
}

// TryPublish enqueues without ever blocking the caller. When the client
// already buffers MaxBufferedRecords records the record is failed with
// kgo.ErrMaxBuffered and OnDrop is called (backpressure: history is not
// precious, the latest location is already in Redis).
func (p *Producer) TryPublish(ctx context.Context, key, value []byte) {
	p.cl.TryProduce(ctx, &kgo.Record{Key: key, Value: value}, func(_ *kgo.Record, err error) {
		switch {
		case err == nil:
		case errors.Is(err, kgo.ErrMaxBuffered):
			if p.OnDrop != nil {
				p.OnDrop()
			}
		default:
			if p.OnErr != nil {
				p.OnErr(err)
			}
		}
	})
}

func (p *Producer) Close(ctx context.Context) {
	_ = p.cl.Flush(ctx)
	p.cl.Close()
}

type Consumer struct {
	cl *kgo.Client
}

func NewConsumer(brokers []string, group, topic string) (*Consumer, error) {
	cl, err := kgo.NewClient(
		kgo.SeedBrokers(brokers...),
		kgo.ConsumerGroup(group),
		kgo.ConsumeTopics(topic),
		kgo.DisableAutoCommit(),
		kgo.AllowAutoTopicCreation(),
		kgo.FetchMaxWait(500*time.Millisecond),
	)
	if err != nil {
		return nil, err
	}
	return &Consumer{cl: cl}, nil
}

// Poll returns up to max records (blocks until some arrive or ctx ends).
func (c *Consumer) Poll(ctx context.Context, max int) ([]*kgo.Record, error) {
	fetches := c.cl.PollRecords(ctx, max)
	if fetches.IsClientClosed() {
		return nil, errors.New("kafka client closed")
	}
	var errs []error
	for _, fe := range fetches.Errors() {
		if errors.Is(fe.Err, context.Canceled) {
			continue
		}
		errs = append(errs, fmt.Errorf("%s/%d: %w", fe.Topic, fe.Partition, fe.Err))
	}
	if len(errs) > 0 {
		slog.Warn("kafka fetch errors", "err", errors.Join(errs...))
	}
	var out []*kgo.Record
	fetches.EachRecord(func(r *kgo.Record) { out = append(out, r) })
	return out, nil
}

// Commit marks everything polled so far as processed.
func (c *Consumer) Commit(ctx context.Context) error { return c.cl.CommitUncommittedOffsets(ctx) }

func (c *Consumer) Close() { c.cl.Close() }
