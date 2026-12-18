package cmd

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os/signal"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/basecamp/kamal-proxy/internal/server"
)

type watchCommand struct {
	cmd      *cobra.Command
	services []string
	events   []string
	filter   server.EventFilter
}

func newWatchCommand() *watchCommand {
	watchCommand := &watchCommand{}
	watchCommand.cmd = &cobra.Command{
		Use:     "watch",
		Short:   "Watch events from the running proxy",
		Aliases: []string{"events"},
		PreRunE: watchCommand.preRun,
		RunE:    watchCommand.run,
		Args:    cobra.NoArgs,
	}

	watchCommand.cmd.Flags().StringSliceVar(&watchCommand.services, "service", nil, "Only watch events for the specified service(s)")
	watchCommand.cmd.Flags().StringSliceVar(&watchCommand.events, "event", nil, "Only watch the specified event type(s)")

	return watchCommand
}

func (c *watchCommand) preRun(cmd *cobra.Command, args []string) error {
	eventTypes := make([]server.EventType, 0, len(c.events))
	for _, raw := range c.events {
		eventType, err := server.ParseEventType(raw)
		if err != nil {
			valid := make([]string, 0, len(server.ValidEventTypes()))
			for _, candidate := range server.ValidEventTypes() {
				valid = append(valid, string(candidate))
			}
			return fmt.Errorf("%w (valid events: %s)", err, strings.Join(valid, ", "))
		}
		eventTypes = append(eventTypes, eventType)
	}

	c.filter = server.EventFilter{
		Services: c.services,
		Events:   eventTypes,
	}
	return nil
}

func (c *watchCommand) run(cmd *cobra.Command, args []string) error {
	baseCtx := cmd.Context()
	if baseCtx == nil {
		baseCtx = context.Background()
	}

	ctx, stop := signal.NotifyContext(baseCtx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	stream, err := server.OpenEventStream(ctx, globalConfig.SocketPath(), c.filter)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	defer stream.Close()

	return copyEventStream(ctx, stream, cmd.OutOrStdout())
}

func copyEventStream(ctx context.Context, stream io.Reader, out io.Writer) error {
	reader := bufio.NewReader(stream)
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 && line[len(line)-1] == '\n' {
			if _, writeErr := out.Write(line); writeErr != nil {
				return writeErr
			}
		}

		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if errors.Is(err, io.EOF) {
				return errors.New("event stream closed by server")
			}
			return err
		}
	}
}
