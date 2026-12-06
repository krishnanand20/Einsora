package loadtest

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/api"
	"github.com/krishnanand20/einsora/controlplane/internal/auth"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
	"github.com/krishnanand20/einsora/controlplane/internal/testutil"
)

// The API a dashboard polls, under many dashboards at once, on SQLite with a team's 200 workloads:
// alone, and while the gateway answers model requests on the same database.
func TestLoadAPI(t *testing.T) {
	loadOnly(t)
	d := phase()
	s := newStack(t)
	ctx := context.Background()
	err := s.st.InTx(ctx, func(q store.Queries) error {
		for i := range 200 {
			state := []domain.State{domain.StateRunning, domain.StateStopped, domain.StateFailed, domain.StatePending}[i%4]
			if err := q.CreateWorkload(ctx, domain.Workload{ID: uuid.New(), TenantID: s.tenant.ID, Name: fmt.Sprintf("nb-%d", i),
				Kind: domain.KindNotebook, State: state, ImageID: "pytorch-notebook", GPUClass: "cpu-2c-8g", GPUCount: 1,
				CreatedBy: "admin@example.test", Region: domain.RegionLocal, CreatedAt: testutil.T0, UpdatedAt: testutil.T0}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(api.New(s.svc, auth.NewLocal(s.svc, auth.Transport{}), slog.New(slog.DiscardHandler), s.st.Ping).Handler())
	t.Cleanup(server.Close)
	before := runtime.NumGoroutine()

	const dashboards = 32
	c := client(server, dashboards)
	paths := []string{"/v1/workloads", "/v1/workloads/" + s.endpoint.ID.String(), "/v1/workloads/" + s.endpoint.ID.String() + "/events", "/v1/machines"}
	get := func(n int) (int, error) {
		req, err := http.NewRequest(http.MethodGet, "http://api.test"+paths[n%len(paths)], nil)
		if err != nil {
			return 0, err
		}
		req.Header.Set("Authorization", "Bearer "+s.apiToken)
		resp, err := c.Do(req)
		if err != nil {
			return 0, err
		}
		_, err = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode, err
	}
	var n sync.Map // each dashboard's next page
	poll := func(client int) (int, error) {
		v, _ := n.LoadOrStore(client, new(int))
		i := v.(*int)
		*i++
		return get(*i + client)
	}

	r := hammer("api: dashboards polling", dashboards, d, poll)
	r.log(t)
	r.only(t, http.StatusOK)

	gw := client(s.gateway, 64)
	key := s.key(t, "app", 0)
	busy := make(chan result, 1)
	go func() {
		busy <- hammer("gateway: alongside the dashboards", 64, d, func(int) (int, error) { return s.chat(gw, key.Token) })
	}()
	r = hammer("api: dashboards polling, gateway busy", dashboards, d, poll)
	g := <-busy
	r.log(t)
	g.log(t)
	r.only(t, http.StatusOK)
	g.only(t, http.StatusOK)
	s.proxy.WaitForCounts()

	c.CloseIdleConnections()
	gw.CloseIdleConnections()
	settles(t, before)
}
