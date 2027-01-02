package main

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"time"
)

func healthCheck() error {
	address := os.Getenv("LISTEN_ADDR")
	if address == "" {
		address = "127.0.0.1:8486"
	}
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return errors.New("invalid health check address")
	}
	switch host {
	case "", "0.0.0.0":
		host = "127.0.0.1"
	case "::":
		host = "::1"
	}
	return probeHealth("http://" + net.JoinHostPort(host, port) + "/health")
}

func probeHealth(target string) error {
	client := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("unexpected health redirect") }}
	response, err := client.Get(target)
	if err != nil {
		return errors.New("health check request failed")
	}
	defer response.Body.Close()
	var body struct {
		Status string `json:"status"`
	}
	if response.StatusCode != http.StatusOK || json.NewDecoder(response.Body).Decode(&body) != nil || body.Status != "ok" {
		return errors.New("adapter is unhealthy")
	}
	return nil
}
