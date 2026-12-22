package main

import (
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// healthcheck probes the UI or API without starting either server.
func healthcheck(raw string) error {
	if raw == "" {
		raw = "http://localhost:8080/"
	}
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	host := u.Hostname()
	tr := &http.Transport{}
	if strings.EqualFold(host, "localhost") || net.ParseIP(host).IsLoopback() {
		// Compose also supports a self-signed certificate on the local API.
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	}
	client := http.Client{Timeout: 4 * time.Second, Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer client.CloseIdleConnections()
	resp, err := client.Get(raw)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("health check: %s", resp.Status)
	}
	_, err = io.Copy(io.Discard, resp.Body)
	return err
}
