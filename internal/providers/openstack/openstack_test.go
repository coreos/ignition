// Copyright 2026 Red Hat, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package openstack

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sync"
	"testing"

	"github.com/coreos/ignition/v2/config/v3_7_experimental/types"
	"github.com/coreos/ignition/v2/internal/log"
	"github.com/coreos/ignition/v2/internal/resource"
)

const testUserdata = `{"ignition": {"version": "3.0.0"}}`

type metadataServer struct {
	// number of meta_data.json requests answered with 404 before the
	// instance becomes known to the metadata service
	notReadyResponses int
	// status code returned for meta_data.json once the instance is known
	metadataStatus int
	// status code returned for user_data instead of serving the userdata
	userdataStatus int
	// whether the instance has userdata
	hasUserdata bool

	mu sync.Mutex
	// whether the instance is known to the metadata service
	ready bool
	// answered requests in order, as "<file> <status code>"
	requests []string
}

func (s *metadataServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	file, status, body := r.URL.Path, http.StatusNotFound, ""
	switch r.URL.Path {
	case "/" + metadataServiceMetadataPath:
		file = "meta_data.json"
		if s.notReadyResponses > 0 {
			s.notReadyResponses--
		} else {
			s.ready = true
			status = s.metadataStatus
			body = `{"uuid": "d8e02d56-2648-49a3-bf97-6be8f1204f38"}`
		}
	case "/" + userdataURLs[resource.IPv4].Path:
		file = "user_data"
		if s.userdataStatus != 0 {
			status = s.userdataStatus
		} else if s.ready && s.hasUserdata {
			status, body = http.StatusOK, testUserdata
		}
	}

	s.requests = append(s.requests, fmt.Sprintf("%s %d", file, status))
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

func (s *metadataServer) start(t *testing.T) url.URL {
	t.Helper()

	if s.metadataStatus == 0 {
		s.metadataStatus = http.StatusOK
	}
	s.ready = s.notReadyResponses == 0
	server := httptest.NewServer(s)
	t.Cleanup(server.Close)
	serverURL, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	userdataURL := userdataURLs[resource.IPv4]
	userdataURL.Scheme = serverURL.Scheme
	userdataURL.Host = serverURL.Host
	return userdataURL
}

func (s *metadataServer) answeredRequests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

// newTestFetcher returns a fetcher which gives up on a fetch after
// totalTimeout seconds.
func newTestFetcher(t *testing.T, totalTimeout int) *resource.Fetcher {
	t.Helper()

	logger := log.New(true)
	fetcher := &resource.Fetcher{Logger: &logger}
	if err := fetcher.UpdateHttpTimeoutsAndCAs(types.Timeouts{
		HTTPTotal: &totalTimeout,
	}, nil, types.Proxy{}); err != nil {
		t.Fatal(err)
	}
	return fetcher
}

func TestFetchUserdata(t *testing.T) {
	tests := []struct {
		name         string
		server       metadataServer
		wantData     string
		wantErr      bool
		wantRequests []string
	}{
		{
			name:         "userdata",
			server:       metadataServer{hasUserdata: true},
			wantData:     testUserdata,
			wantRequests: []string{"user_data 200"},
		},
		{
			name:   "no userdata",
			server: metadataServer{},
			wantRequests: []string{
				"user_data 404",
				"meta_data.json 200",
				"user_data 404",
			},
		},
		{
			name:     "userdata after metadata service becomes ready",
			server:   metadataServer{notReadyResponses: 2, hasUserdata: true},
			wantData: testUserdata,
			wantRequests: []string{
				"user_data 404",
				"meta_data.json 404",
				"meta_data.json 404",
				"meta_data.json 200",
				"user_data 200",
			},
		},
		{
			name:   "no userdata after metadata service becomes ready",
			server: metadataServer{notReadyResponses: 2},
			wantRequests: []string{
				"user_data 404",
				"meta_data.json 404",
				"meta_data.json 404",
				"meta_data.json 200",
				"user_data 404",
			},
		},
		{
			name:         "userdata without instance metadata",
			server:       metadataServer{metadataStatus: http.StatusNotFound, hasUserdata: true},
			wantData:     testUserdata,
			wantRequests: []string{"user_data 200"},
		},
		{
			name:   "no userdata and instance metadata request fails",
			server: metadataServer{metadataStatus: http.StatusForbidden},
			wantRequests: []string{
				"user_data 404",
				"meta_data.json 403",
			},
		},
		{
			name:         "userdata request fails",
			server:       metadataServer{userdataStatus: http.StatusForbidden},
			wantErr:      true,
			wantRequests: []string{"user_data 403"},
		},
	}

	for i := range tests {
		tt := &tests[i]
		t.Run(tt.name, func(t *testing.T) {
			userdataURL := tt.server.start(t)

			data, err := fetchUserdata(newTestFetcher(t, 10), userdataURL)
			if (err != nil) != tt.wantErr {
				t.Fatalf("got error %v, want error %t", err, tt.wantErr)
			}
			if string(data) != tt.wantData {
				t.Errorf("got data %q, want %q", data, tt.wantData)
			}
			if got := tt.server.answeredRequests(); !slices.Equal(got, tt.wantRequests) {
				t.Errorf("got requests %q, want %q", got, tt.wantRequests)
			}
		})
	}
}

func TestFetchUserdataMetadataServiceNeverReady(t *testing.T) {
	// the metadata service never learns about the instance and keeps
	// answering every request with 404
	server := metadataServer{metadataStatus: http.StatusNotFound}
	userdataURL := server.start(t)

	data, err := fetchUserdata(newTestFetcher(t, 1), userdataURL)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(data) != 0 {
		t.Errorf("got data %q, want none", data)
	}

	// the instance metadata is retried until the fetch timeout expires, and
	// the userdata is not requested again
	requests := server.answeredRequests()
	if len(requests) < 3 {
		t.Fatalf("got requests %q, want the userdata request and at least 2 instance metadata requests", requests)
	}
	if requests[0] != "user_data 404" {
		t.Errorf("got first request %q, want %q", requests[0], "user_data 404")
	}
	for _, request := range requests[1:] {
		if request != "meta_data.json 404" {
			t.Errorf("got request %q after the userdata request, want %q", request, "meta_data.json 404")
		}
	}
}

func TestFetchConfigParallel(t *testing.T) {
	t.Run("waits for a slow endpoint after another one failed", func(t *testing.T) {
		failing := metadataServer{userdataStatus: http.StatusForbidden}
		slow := metadataServer{notReadyResponses: 2, hasUserdata: true}
		urls := []url.URL{failing.start(t), slow.start(t)}

		data, err := fetchConfigParallel(newTestFetcher(t, 10), urls)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if string(data) != testUserdata {
			t.Errorf("got data %q, want %q", data, testUserdata)
		}
	})

	t.Run("fails once every endpoint failed", func(t *testing.T) {
		first := metadataServer{userdataStatus: http.StatusForbidden}
		second := metadataServer{userdataStatus: http.StatusForbidden}
		urls := []url.URL{first.start(t), second.start(t)}

		data, err := fetchConfigParallel(newTestFetcher(t, 10), urls)
		if err == nil {
			t.Fatalf("expected an error, got data %q", data)
		}
		want := []string{"user_data 403"}
		for _, server := range []*metadataServer{&first, &second} {
			if got := server.answeredRequests(); !slices.Equal(got, want) {
				t.Errorf("got requests %q, want %q", got, want)
			}
		}
	})
}
