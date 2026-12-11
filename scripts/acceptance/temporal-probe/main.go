// Command temporal-probe proves the Temporal frontend can route to history,
// which is the path a run read uses. It queries a workflow that does not
// exist: the frontend must reach history to answer NotFound. While the
// frontend's history membership is still forming it answers Unavailable or
// hangs, so the probe retries until the deadline.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"time"

	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
)

func main() {
	hostport := flag.String("hostport", "127.0.0.1:7233", "Temporal frontend host:port")
	namespace := flag.String("namespace", "default", "Temporal namespace")
	timeout := flag.Duration("timeout", time.Minute, "how long to wait for the path")
	flag.Parse()

	c, err := client.NewLazyClient(client.Options{HostPort: *hostport, Namespace: *namespace})
	if err != nil {
		fmt.Fprintf(os.Stderr, "temporal probe: dial: %v\n", err)
		os.Exit(1)
	}
	defer c.Close()

	start := time.Now()
	deadline := start.Add(*timeout)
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
