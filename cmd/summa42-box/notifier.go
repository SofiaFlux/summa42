package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/SofiaFlux/summa42/internal/clock"
	"github.com/SofiaFlux/summa42/internal/localconfig"
	"github.com/SofiaFlux/summa42/internal/notify"
	"github.com/SofiaFlux/summa42/internal/operations"
	summa42runtime "github.com/SofiaFlux/summa42/internal/runtime"
	state "github.com/SofiaFlux/summa42/internal/state/sqlite"
)

// run-notifier tells the Owner what needs them (development plan, card
// M3-T3): it polls the Collective's state, queues each event once and sends
// the queue to a Discord webhook. Messages go through the external-operation
// boundary, except the two that say the Collective is frozen or in safe mode.
// See internal/notify for what a message may contain.

func parseNotifierFlags(args []string) (webhookFile string, interval time.Duration, once bool, err error) {
	flags := flag.NewFlagSet("run-notifier", flag.ContinueOnError)
	flags.StringVar(&webhookFile, "webhook-file", "", "absolute path of a private file (mode 0600) holding the Discord webhook address")
	flags.DurationVar(&interval, "interval", time.Minute, "interval between checks")
	flags.BoolVar(&once, "once", false, "check and send once, then exit")
	if err = flags.Parse(args); err != nil {
		return
	}
	if flags.NArg() != 0 || !filepath.IsAbs(webhookFile) {
		err = errors.New("run-notifier requires an absolute --webhook-file and no positional arguments")
		return
	}
	if interval < 10*time.Second {
		err = errors.New("run-notifier requires an --interval of at least 10s")
	}
	return
}

// notifierTick collects, queues and sends once, and reports in one line.
func notifierTick(ctx context.Context, store *state.Store, outbox *notify.Outbox, sender notify.Sender, boundary *notify.Boundary, now time.Time, log io.Writer) error {
	events, err := notify.Collect(ctx, store, now)
	if err != nil {
		return err
	}
	queued, err := outbox.Enqueue(ctx, events)
	if err != nil {
		return err
	}
	result, err := outbox.Deliver(ctx, sender, boundary)
	if queued > 0 || result != (notify.DeliveryResult{}) {
		fmt.Fprintf(log, "notifier: queued=%d delivered=%d not_sent=%d unknown=%d refused=%d\n", queued, result.Delivered, result.NotSent, result.Unknown, result.Refused)
	}
	return err
}

// openNotifierBox opens the Box with the notification provider only, and
// refuses to start without the budget the messages are charged to.
func openNotifierBox(ctx context.Context, cfg localconfig.Config, sender notify.Sender) (*summa42runtime.Box, error) {
	material, err := loadStartupMaterial(ctx, cfg)
	if err != nil {
		return nil, err
	}
	box, err := summa42runtime.Open(ctx, summa42runtime.Config{
		StatePath: cfg.DatabasePath, EvidencePath: cfg.EvidencePath, CollectiveID: cfg.CollectiveID, OwnerPrincipalID: cfg.OwnerPrincipalID,
		PolicyEngine: material.policyEngine, OperationProviders: []operations.Provider{notify.NewProvider(sender)},
	})
	if err != nil {
		return nil, err
	}
	if _, err := box.Resources.Envelope(ctx, notify.EnvelopeID); err != nil {
		box.Close()
		return nil, fmt.Errorf("notifications need their own budget, one unit a message; create it with: summa42 envelope create %s --limit 1000 --reason \"Owner notifications\" (%w)", notify.EnvelopeID, err)
	}
	return box, nil
}

func notifierBoundary(box *summa42runtime.Box) *notify.Boundary {
	return &notify.Boundary{Emergency: box.Emergency, Execution: box.Execution, Operations: box.Operations, Verification: box.Verification, Evidence: box.Evidence}
}

func runNotifier(ctx context.Context, args []string) error {
	if ctx == nil {
		return errors.New("Box context is required")
	}
	webhookFile, interval, once, err := parseNotifierFlags(args)
	if err != nil {
		return err
	}
	sender, err := notify.NewDiscordSender(webhookFile)
	if err != nil {
		return err
	}
	home, err := localconfig.ResolveHome("")
	if err != nil {
		return err
	}
	cfg, err := localconfig.Load(home)
	if err != nil {
		return fmt.Errorf("load initialized Collective: %w", err)
	}
	box, err := openNotifierBox(ctx, cfg, sender)
	if err != nil {
		return err
	}
	defer box.Close()
	store, boundary := box.Store, notifierBoundary(box)
	outbox := notify.NewOutbox(store, clock.System{})
	for {
		if err := notifierTick(ctx, store, outbox, sender, boundary, time.Now().UTC(), os.Stderr); err != nil && ctx.Err() == nil {
			if once {
				return err
			}
			fmt.Fprintln(os.Stderr, "notifier:", err)
		}
		if once {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(interval):
		}
	}
}
