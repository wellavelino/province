//go:build !machines

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"time"
)

// alert is the part of an Alertmanager webhook that says what it is about.
type alert struct {
	Status string            `json:"status"`
	Alerts []json.RawMessage `json:"alerts"`
}

// watch stands in for a monitoring system: when the shop stops being healthy it
// sends one alert, and one more when the shop is healthy again. An alert that
// did not arrive is sent again.
func watch(ctx context.Context, shopURL, alertURL, token string, every time.Duration) {
	told := "resolved"
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		status := "firing"
		if resp, err := httpClient.Get(shopURL + "/health"); err != nil {
			log.Print("the shop does not answer: ", err)
		} else {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				status = "resolved"
			}
		}
		if status != told {
			if reply, err := sendAlert(ctx, alertURL, token, status); err != nil {
				log.Printf("alert (%s): %v", status, err)
			} else {
				log.Printf("alert (%s) sent; the reply: %s", status, reply)
				told = status
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func sendAlert(ctx context.Context, url, token, status string) (string, error) {
	body, err := json.Marshal(alert{Status: status, Alerts: []json.RawMessage{[]byte(`{"labels":{"alertname":"ShopStuck"}}`)}})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	reply, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err == nil && resp.StatusCode/100 != 2 {
		err = fmt.Errorf("the answer is %s: %s", resp.Status, bytes.TrimSpace(reply))
	}
	return string(bytes.TrimSpace(reply)), err
}

func watchCmd(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("watch", flag.ExitOnError)
	shopURL := fs.String("shop", "http://localhost:8000", "the shop's address")
	alertURL := fs.String("alert", "http://127.0.0.1:9099/alert", "where to send alerts")
	tokenFile := fs.String("token-file", "", "file with the token to send")
	_ = fs.Parse(args)
	if *tokenFile == "" {
		return errors.New("watch needs --token-file")
	}
	token, err := os.ReadFile(*tokenFile)
	if err != nil {
		return err
	}
	watch(ctx, *shopURL, *alertURL, strings.TrimSpace(string(token)), time.Second)
	return nil
}
