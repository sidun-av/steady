package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestHealthAsksWhereItListens(t *testing.T) {
	ok := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	for _, addr := range []string{"127.0.0.1:0", "[::1]:0", "0.0.0.0:0", ":0"} {
		l, err := net.Listen("tcp", addr)
		if err != nil {
			t.Log(addr, err) // a machine without IPv6
			continue
		}
		s := &httptest.Server{Listener: l, Config: &http.Server{Handler: ok}}
		s.Start()
		_, port, _ := net.SplitHostPort(l.Addr().String())
		host, _, _ := net.SplitHostPort(addr)
		if !healthy(net.JoinHostPort(host, port)) {
			t.Error(addr, "is called unhealthy")
		}
		s.Close()
	}
}
