package agentcmd

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// pollEvery is how often a waiting node asks whether it has been approved.
var pollEvery = 2 * time.Second

// runRequestFlow asks the control plane to let this node join, shows the code
// to match in the web UI, and waits for an admin to decide.
func runRequestFlow(ctx context.Context, c *http.Client, base string, fields map[string]interface{}, tokenFile string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	status, body, err := postJSON(c, base+"/join-requests", fields)
	if err != nil {
		return err
	}
	if status != http.StatusCreated {
		return fmt.Errorf("control plane refused the request (HTTP %d): %s", status, strings.TrimSpace(string(body)))
	}
	var created struct {
		PollToken string    `json:"poll_token"`
		Code      string    `json:"code"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := json.Unmarshal(body, &created); err != nil || created.PollToken == "" {
		return fmt.Errorf("unexpected response from control plane")
	}
	fmt.Printf("\nAsking to join. In the web UI, open Nodes and approve the request showing this code:\n\n    %s\n\nWaiting for approval (the request expires at %s)...\n",
		created.Code, created.ExpiresAt.Local().Format("15:04"))

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pollEvery):
		}
		status, body, err = postJSON(c, base+"/join-requests/poll", map[string]string{"poll_token": created.PollToken})
		if err != nil {
			fmt.Printf("  (could not reach the control plane, trying again: %v)\n", err)
			continue
		}
		if status != http.StatusOK {
			return fmt.Errorf("control plane refused the poll (HTTP %d): %s", status, strings.TrimSpace(string(body)))
		}
		done, err := handlePoll(body, tokenFile)
		if done || err != nil {
			return err
		}
	}
}

// handlePoll acts on one poll reply. It reports done when the loop should stop.
func handlePoll(body []byte, tokenFile string) (bool, error) {
	var poll struct {
		Status    string `json:"status"`
		Collected bool   `json:"collected"`
	}
	if err := json.Unmarshal(body, &poll); err != nil {
		return true, fmt.Errorf("unexpected response from control plane")
	}
	switch poll.Status {
	case "pending":
		return false, nil
	case "denied":
		return true, fmt.Errorf("an admin denied this request")
	case "expired":
		return true, fmt.Errorf("the request expired before anyone approved it; run the command again")
	case "approved":
		if poll.Collected {
			return true, fmt.Errorf("this request was approved but its token was already collected; ask an admin to remove the node and request again")
		}
		return true, finishJoin(body, tokenFile)
	}
	return true, fmt.Errorf("unexpected status %q from control plane", poll.Status)
}
