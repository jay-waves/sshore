package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/jay-waves/sshore/internal/termui"
	sshio "github.com/jay-waves/sshore/pty/legacy/ssh"
)

func runPing(parsed cliArguments) (int, error) {
	debugf("measuring SSH latency: target=%s count=%d", parsed.operand(0), parsed.integer("--count"))
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	connection := sshio.Options{
		Host: parsed.operand(0), Args: parsed.ssh,
		Confirm: confirmSSHHost, Secret: promptSSHSecret,
	}
	summary, err := measureSSHPing(ctx, connection, parsed.integer("--count"), os.Stderr)
	if err != nil {
		debugf("SSH latency measurement failed: target=%s error=%v", parsed.operand(0), err)
		return 1, err
	}
	debugf("SSH latency measurement complete: target=%s batches=%d", parsed.operand(0), len(summary.batches))
	_, err = fmt.Fprintln(os.Stdout, summary.render(termui.ColorEnabled(os.Stdout)))
	return 0, err
}

const pingBatchSize = 10

type pingBatch struct {
	minimum, total, maximum time.Duration
	count                   int
}

func (b *pingBatch) add(elapsed time.Duration) {
	if b.count == 0 || elapsed < b.minimum {
		b.minimum = elapsed
	}
	if elapsed > b.maximum {
		b.maximum = elapsed
	}
	b.total += elapsed
	b.count++
}

type pingSummary struct {
	connection time.Duration
	batches    []pingBatch
}

func (s pingSummary) render(color bool) string {
	var out strings.Builder
	fmt.Fprintf(&out, "%s: %s", termui.Render(color, termui.Heading, "SSH connection"), s.connection.Round(time.Microsecond))
	for i, batch := range s.batches {
		fmt.Fprintf(&out, "\n%s %d (%d samples): min %s, avg %s, max %s", termui.Render(color, termui.Heading, "SSH RTT"), i+1, batch.count, batch.minimum.Round(time.Microsecond), (batch.total / time.Duration(batch.count)).Round(time.Microsecond), batch.maximum.Round(time.Microsecond))
	}
	return out.String()
}

func measureSSHPing(ctx context.Context, options sshio.Options, count int, diagnostic io.Writer) (pingSummary, error) {
	if count == 0 {
		count = 30
	}
	start := time.Now()
	options = withSSHDiagnostics(options, diagnostic, nil)
	client, err := sshio.Dial(ctx, options)
	connectionTime := time.Since(start)
	if err != nil {
		return pingSummary{}, err
	}
	defer client.Close()

	probeContext, cancel := context.WithTimeout(ctx, 30*time.Second+time.Duration((count-1)/pingBatchSize)*time.Second)
	defer cancel()
	stop := context.AfterFunc(probeContext, func() { client.Close() })
	defer stop()

	batches, err := measurePingSamples(probeContext, client, count)
	if err != nil {
		if probeContext.Err() != nil {
			err = probeContext.Err()
		}
		return pingSummary{}, fmt.Errorf("SSH ping: %w", err)
	}
	return pingSummary{connection: connectionTime, batches: batches}, nil
}

func measurePingSamples(ctx context.Context, client *sshio.Client, count int) ([]pingBatch, error) {
	batches := make([]pingBatch, 0, (count+pingBatchSize-1)/pingBatchSize)
	var batch pingBatch
	for i := range count {
		start := time.Now()
		if err := client.Ping(); err != nil {
			return nil, err
		}
		batch.add(time.Since(start))
		if batch.count == pingBatchSize || i == count-1 {
			batches = append(batches, batch)
			batch = pingBatch{}
			if i+1 < count {
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(time.Second):
				}
			}
		}
	}
	return batches, nil
}
