package teleop_test

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/open-ships/teleop"
	"github.com/open-ships/teleop/action"
	"github.com/open-ships/teleop/testkit"
)

func closeExample(c io.Closer) {
	if err := c.Close(); err != nil {
		panic(err)
	}
}

func ExampleWithDeferredStart() {
	ctx := context.Background()
	src := testkit.NewFakeSource(teleop.Descriptor{}, 1)
	held := teleop.State{}
	held.SetButton(teleop.ButtonFaceSouth, true)
	if err := src.Push(ctx, held); err != nil {
		panic(err)
	}

	mapper, err := action.NewChecked(action.OnButton("confirm", teleop.ButtonFaceSouth, teleop.PhasePressed))
	if err != nil {
		panic(err)
	}
	controller, err := teleop.NewController(src, teleop.WithDeferredStart(), teleop.WithProcessor(mapper))
	if err != nil {
		panic(err)
	}
	defer closeExample(controller)

	// Subscribing starts ingestion after the reader is attached.
	sub, err := controller.Subscribe(teleop.SubscriptionOptions{Delivery: teleop.DeliveryLossless})
	if err != nil {
		panic(err)
	}
	defer closeExample(sub)
	for {
		event, err := sub.Next(ctx)
		if err != nil {
			panic(err)
		}
		switch e := event.(type) {
		case action.Event:
			// The button proposed an action. The application is read-only.
			// Record the refusal with its cause. Recording sends no output.
			_, err := controller.RecordCommandSync(ctx, teleop.Command{
				Name: string(e.Action), Authorized: false, Reason: "read-only session",
				Causes: []teleop.EventID{e.Meta.ID},
			})
			if err != nil {
				panic(err)
			}
		case teleop.CommandEvent:
			fmt.Println(e.Command, e.Authorized, e.Reason)
			return
		}
	}
	// Output: confirm false read-only session
}

func ExampleController_Subscribe_late() {
	ctx := context.Background()
	src := testkit.NewFakeSource(teleop.Descriptor{}, 1)
	controller, err := teleop.NewController(src, teleop.WithDeferredStart())
	if err != nil {
		panic(err)
	}
	defer closeExample(controller)
	first, err := controller.Subscribe(teleop.SubscriptionOptions{})
	if err != nil {
		panic(err)
	}
	defer closeExample(first)
	for {
		event, err := first.Next(ctx)
		if err != nil {
			panic(err)
		}
		if event.Kind() == teleop.EventCapabilities {
			break
		}
	}

	// The connection and capabilities are both latched. Only the first
	// fits this deliberately small queue. Drain it before reading the error.
	late, err := controller.Subscribe(teleop.SubscriptionOptions{Delivery: teleop.DeliveryLossless, Buffer: 1})
	if err != nil {
		panic(err)
	}
	defer closeExample(late)
	event, err := late.Next(ctx)
	if err != nil {
		panic(err)
	}
	fmt.Println(event.Kind() == teleop.EventConnection)
	_, err = late.Next(ctx)
	fmt.Println(errors.Is(err, teleop.ErrSubscriptionOverflow), late.Stats().Dropped)
	// Output:
	// true
	// true 1
}
