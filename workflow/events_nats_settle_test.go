package workflow_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/f1bonacc1/ebind/embed"
	"github.com/f1bonacc1/ebind/workflow"
)

// The scheduler's event settlement (#53) relies on two NatsBus properties:
// every delivery carries PublishedAt (the JetStream message timestamp, the
// same on every redelivery, so the retry window is measured from the first
// publish), and a Nak'ed event is delivered again.
func TestNatsBus_NakRedeliversWithPublishedAt(t *testing.T) {
	node, err := embed.StartNode(embed.NodeConfig{ServerName: "bus-" + t.Name(), Port: -1, StoreDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(node.Shutdown)
	nc, err := nats.Connect(node.ClientURL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	js, _ := jetstream.New(nc)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	bus, err := workflow.NewNatsBus(ctx, js, 1)
	if err != nil {
		t.Fatal(err)
	}

	type delivery struct{ ev workflow.Event }
	// The first delivery is Nak'ed, every later one Ack'ed.
	got := make(chan delivery, 4)
	var n atomic.Int32
	sub, err := bus.Subscribe(ctx, "DAG.>", func(ev workflow.Event) {
		if n.Add(1) == 1 {
			_ = ev.Nak()
		} else {
			_ = ev.Ack()
		}
		got <- delivery{ev}
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sub.Stop() })

	before := time.Now()
	ev := workflow.Event{Kind: workflow.EventCompleted, DAGID: "d1", StepID: "a", Status: workflow.StatusDone}
	data, _ := workflow.MarshalEvent(ev)
	if err := bus.Publish(ctx, workflow.EventSubject(ev), data); err != nil {
		t.Fatal(err)
	}

	var first, second delivery
	for i, d := range []*delivery{&first, &second} {
		select {
		case *d = <-got:
		case <-time.After(5 * time.Second):
			t.Fatalf("delivery %d never arrived", i+1)
		}
	}
	if first.ev.PublishedAt.IsZero() {
		t.Fatal("PublishedAt not set on delivery")
	}
	if d := first.ev.PublishedAt.Sub(before); d < -time.Second || d > 5*time.Second {
		t.Fatalf("PublishedAt %v is not the publish time (published at %v)", first.ev.PublishedAt, before)
	}
	if !second.ev.PublishedAt.Equal(first.ev.PublishedAt) {
		t.Fatalf("redelivery PublishedAt %v differs from first %v", second.ev.PublishedAt, first.ev.PublishedAt)
	}
	select {
	case d := <-got:
		t.Fatalf("event delivered again after Ack: %+v", d.ev)
	case <-time.After(1500 * time.Millisecond):
	}
}
