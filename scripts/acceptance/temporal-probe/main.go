// Command temporal-probe proves the Temporal frontend can route to history,
// which is the path a run read uses. It queries a workflow that does not
// exist: the frontend must reach history to answer NotFound. While the
// frontend's history membership is still forming it answers Unavailable or
// hangs, so the probe retries until the deadline.
//
// Two more modes let acceptance inspect a card without a Temporal CLI: -mode
// card prints one card workflow's state as JSON, and -mode terminate ends a
// claim so the check that starts it can start it again. -mode terminate-prefix
// ends every running workflow whose id starts with a prefix, which cleanup uses
// so a parked card's reminder timer does not outlive its acceptance run.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"time"

	"go.temporal.io/api/serviceerror"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
)

func main() {
	hostport := flag.String("hostport", "127.0.0.1:7233", "Temporal frontend host:port")
	namespace := flag.String("namespace", "default", "Temporal namespace")
	timeout := flag.Duration("timeout", time.Minute, "how long to wait for the path")
	mode := flag.String("mode", "ready", "ready, card, terminate, or terminate-prefix")
	workflowID := flag.String("workflow-id", "", "workflow id for card and terminate")
	prefix := flag.String("prefix", "", "workflow id prefix for terminate-prefix")
	queryType := flag.String("query-type", "card", "card workflow query name")
	flag.Parse()

	c, err := client.NewLazyClient(client.Options{HostPort: *hostport, Namespace: *namespace})
	if err != nil {
		fmt.Fprintf(os.Stderr, "temporal probe: dial: %v\n", err)
		os.Exit(1)
	}
	defer c.Close()

	switch *mode {
	case "ready":
		probeReady(c, *timeout)
	case "card":
		printCard(c, *workflowID, *queryType, *timeout)
	case "terminate":
		terminate(c, *workflowID)
	case "terminate-prefix":
		terminatePrefix(c, *namespace, *prefix, *timeout)
	default:
		fmt.Fprintf(os.Stderr, "temporal probe: unknown mode %q\n", *mode)
		os.Exit(1)
	}
}

// probeReady waits until the frontend can reach history.
func probeReady(c client.Client, timeout time.Duration) {
	start := time.Now()
	deadline := start.Add(timeout)
	var last error
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, err := c.QueryWorkflow(ctx, "acceptance-temporal-path-probe", "", "__acceptance_probe__")
		cancel()
		var notFound *serviceerror.NotFound
		switch {
		case errors.As(err, &notFound):
			// History answered: the workflow does not exist, which is a
			// successful probe of the path.
			fmt.Printf("ready after %.1fs\n", time.Since(start).Seconds())
			return
		case err == nil:
			// A workflow with this id answered; the path is up too.
			fmt.Printf("ready after %.1fs\n", time.Since(start).Seconds())
			return
		}
		last = err
		if time.Now().After(deadline) {
			fmt.Fprintf(os.Stderr, "not ready after %s: %v\n", time.Since(start).Round(time.Second), last)
			os.Exit(1)
		}
		time.Sleep(time.Second)
	}
}

// printCard writes one card's state as JSON, retrying while the card or the
// path is not there yet.
func printCard(c client.Client, workflowID, queryType string, timeout time.Duration) {
	if workflowID == "" {
		fmt.Fprintln(os.Stderr, "temporal probe: -workflow-id is required for -mode card")
		os.Exit(2)
	}
	deadline := time.Now().Add(timeout)
	var last error
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		value, err := c.QueryWorkflow(ctx, workflowID, "", queryType)
		cancel()
		if err == nil {
			var state map[string]any
			if err := value.Get(&state); err != nil {
				fmt.Fprintf(os.Stderr, "temporal probe: decode card state: %v\n", err)
				os.Exit(1)
			}
			encoded, err := json.Marshal(state)
			if err != nil {
				fmt.Fprintf(os.Stderr, "temporal probe: encode card state: %v\n", err)
				os.Exit(1)
			}
			fmt.Printf("%s\n", encoded)
			return
		}
		last = err
		if time.Now().After(deadline) {
			fmt.Fprintf(os.Stderr, "temporal probe: card %q not readable: %v\n", workflowID, last)
			os.Exit(1)
		}
		time.Sleep(time.Second)
	}
}

// terminate ends a card's claim and ignores one that never ran, so an
// acceptance rerun starts from a clean card.
func terminate(c client.Client, workflowID string) {
	if workflowID == "" {
		fmt.Fprintln(os.Stderr, "temporal probe: -workflow-id is required for -mode terminate")
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	err := c.TerminateWorkflow(ctx, workflowID, "", "acceptance reset")
	if err == nil {
		fmt.Printf("terminated %s\n", workflowID)
		return
	}
	var notFound *serviceerror.NotFound
	if errors.As(err, &notFound) {
		fmt.Printf("no claim for %s\n", workflowID)
		return
	}
	fmt.Fprintf(os.Stderr, "temporal probe: terminate %q: %v\n", workflowID, err)
	os.Exit(1)
}

// terminatePrefix ends every running workflow whose id starts with prefix and
// prints one line per workflow. Acceptance calls it on exit: a card workflow
// parks at a gate and stays running, so its reminder timer would otherwise fire
// an hour later, during a later acceptance run on the same task queue.
func terminatePrefix(c client.Client, namespace, prefix string, timeout time.Duration) {
	if prefix == "" {
		fmt.Fprintln(os.Stderr, "temporal probe: -prefix is required for -mode terminate-prefix")
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	query := fmt.Sprintf("WorkflowId STARTS_WITH %q AND ExecutionStatus = \"Running\"", prefix)
	var token []byte
	count := 0
	for {
		response, err := c.ListWorkflow(ctx, &workflowservice.ListWorkflowExecutionsRequest{
			Namespace:     namespace,
			PageSize:      100,
			NextPageToken: token,
			Query:         query,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "temporal probe: list %q: %v\n", prefix, err)
			os.Exit(1)
		}
		for _, info := range response.Executions {
			id := info.Execution.GetWorkflowId()
			if id == "" {
				continue
			}
			if err := c.TerminateWorkflow(ctx, id, "", "acceptance cleanup"); err != nil {
				var notFound *serviceerror.NotFound
				if errors.As(err, &notFound) {
					continue
				}
				fmt.Fprintf(os.Stderr, "temporal probe: terminate %q: %v\n", id, err)
				os.Exit(1)
			}
			fmt.Printf("terminated %s\n", id)
			count++
		}
		token = response.NextPageToken
		if len(token) == 0 {
			break
		}
	}
	fmt.Printf("terminated %d workflows with prefix %s\n", count, prefix)
}
