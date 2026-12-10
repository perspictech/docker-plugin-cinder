package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gophercloud/gophercloud/v2"
	"github.com/gophercloud/gophercloud/v2/openstack/blockstorage/v3/volumes"
	log "github.com/sirupsen/logrus"
)

const (
	testServer = "cb1dda33-120d-4211-9e62-fb1e44576af3"
	testVolume = "6a5bd9fd-4715-4a86-b8ef-8683994d0aad"
)

func testPlugin(t *testing.T, handler http.HandlerFunc) plugin {
	t.Helper()

	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	client := &gophercloud.ServiceClient{
		ProviderClient: &gophercloud.ProviderClient{HTTPClient: *srv.Client()},
		Endpoint:       srv.URL + "/",
	}

	return plugin{
		blockClient:   client,
		computeClient: client,
		config:        &tConfig{MachineID: testServer},
	}
}

func testLogger() *log.Entry {
	return log.NewEntry(log.StandardLogger())
}

// Cinder reports the volume available right away, but Nova keeps listing the
// attachment for two more polls, as seen on 2026-12-07. detachAndWait must
// not return before Nova has dropped it.
func TestDetachAndWaitWaitsForNova(t *testing.T) {
	var novaGets atomic.Int32

	p := testPlugin(t, func(w http.ResponseWriter, r *http.Request) {
		attachment := "/servers/" + testServer + "/os-volume_attachments/" + testVolume

		switch {
		case r.Method == http.MethodDelete && r.URL.Path == attachment:
			w.WriteHeader(http.StatusAccepted)
		case r.Method == http.MethodGet && r.URL.Path == attachment:
			if novaGets.Add(1) <= 2 {
				fmt.Fprintf(w, `{"volumeAttachment": {"id": %q, "volumeId": %q, "serverId": %q}}`, testVolume, testVolume, testServer)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodGet && r.URL.Path == "/volumes/"+testVolume:
			fmt.Fprintf(w, `{"volume": {"id": %q, "status": "available", "attachments": []}}`, testVolume)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	})

	vol := &volumes.Volume{
		ID:          testVolume,
		Status:      "in-use",
		Attachments: []volumes.Attachment{{ID: testVolume, ServerID: testServer}},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	got, err := p.detachAndWait(ctx, vol, "", testLogger())
	if err != nil {
		t.Fatalf("detachAndWait: %v", err)
	}
	if got.Status != "available" {
		t.Errorf("status = %q, want available", got.Status)
	}
	if n := novaGets.Load(); n != 3 {
		t.Errorf("Nova was asked %d times, want 3 (two still attached, then gone)", n)
	}
}

func TestAttachVolumeRetriesAlreadyAttached(t *testing.T) {
	var posts atomic.Int32

	p := testPlugin(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/servers/"+testServer+"/os-volume_attachments" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}

		if posts.Add(1) == 1 {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprintf(w, `{"badRequest": {"code": 400, "message": "Invalid volume: volume %s is already attached to instances: %s"}}`, testVolume, testServer)
			return
		}

		fmt.Fprintf(w, `{"volumeAttachment": {"id": %q, "volumeId": %q, "serverId": %q}}`, testVolume, testVolume, testServer)
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := p.attachVolume(ctx, testVolume, testLogger()); err != nil {
		t.Fatalf("attachVolume: %v", err)
	}
	if n := posts.Load(); n != 2 {
		t.Errorf("attach was tried %d times, want 2", n)
	}
}

func TestAttachVolumeDoesNotRetryOtherErrors(t *testing.T) {
	var posts atomic.Int32

	p := testPlugin(t, func(w http.ResponseWriter, r *http.Request) {
		posts.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `{"badRequest": {"code": 400, "message": "Invalid volume: volume is in error state"}}`)
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	err := p.attachVolume(ctx, testVolume, testLogger())
	if err == nil || !strings.Contains(err.Error(), "error state") {
		t.Fatalf("attachVolume error = %v, want the error state failure", err)
	}
	if n := posts.Load(); n != 1 {
		t.Errorf("attach was tried %d times, want 1", n)
	}
}

func TestAttachedTo(t *testing.T) {
	p := plugin{config: &tConfig{MachineID: testServer}}
	vol := &volumes.Volume{Attachments: []volumes.Attachment{{ServerID: strings.ToUpper(testServer)}}}

	if !p.attachedTo(vol, testServer) {
		t.Error("attachment to this machine not recognised")
	}
	if p.attachedTo(vol, "3c515e39-68bb-47ad-9fb6-dc6dae4e7924") {
		t.Error("attachment to this machine reported for another server")
	}
}
