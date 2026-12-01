package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mia0x75/brolly/storage"
	"github.com/stretchr/testify/require"
)

func TestSearchWindowWaitsForMaintenanceAcrossMidnight(t *testing.T) {
	for _, dimension := range []string{storage.DimensionDomain, storage.DimensionClient} {
		for _, window := range []struct {
			name string
			days int
		}{{window7Days, 7}, {window30Days, 30}} {
			t.Run(dimension+"/"+window.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					require.NoError(t, storage.CloseDB())
					require.NoError(t, storage.InitDB(filepath.Join(t.TempDir(), "search-window.db")))
					defer func() { require.NoError(t, storage.CloseDB()) }()
					untilMidnight := time.Until(time.Unix(storage.DayBucket(time.Now()), 0).AddDate(0, 0, 1))
					time.Sleep(untilMidnight - time.Second)
					previous := time.Now()
					batch, err := storage.NewBatch()
					require.NoError(t, err)
					defer storage.RollbackBatch(batch)
					for _, entry := range []struct {
						bucket int64
						count  uint64
					}{{storage.WindowStart(previous, window.days), 10}, {storage.DayBucket(previous), 5}} {
						require.NoError(t, storage.UpsertMetrics(batch, []storage.MetricInput{{
							Dimension: dimension, Granularity: storage.GranularityDay, BucketStart: entry.bucket,
							Entity: "boundary.example", EntityLabel: "boundary.example", Delta: storage.MetricsDelta{Total: entry.count},
						}}))
					}
					require.NoError(t, storage.CommitBatch(batch))
					require.NoError(t, storage.MaintainWindowRollups(previous))
					locked, release := make(chan struct{}), make(chan struct{})
					maintenance := make(chan error, 1)
					var once sync.Once
					unblock := func() { once.Do(func() { close(release) }) }
					go func() {
						maintenance <- storage.WithWindowRollupUpdateContext(t.Context(), func() error {
							close(locked)
							<-release

							return nil
						})
					}()
					defer func() { unblock(); require.NoError(t, <-maintenance) }()
					<-locked
					handler := handleSearchDomains
					if dimension == storage.DimensionClient {
						handler = handleSearchClients
					}
					response := httptest.NewRecorder()
					finished := make(chan struct{})
					go func() {
						defer close(finished)
						handler(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet,
							"/?range="+window.name+"&query=boundary", nil))
					}()
					synctest.Wait()
					time.Sleep(2 * time.Second)
					require.NotEqual(t, storage.DayBucket(previous), storage.DayBucket(time.Now()))
					unblock()
					<-finished
					require.Equal(t, http.StatusOK, response.Code)
					var got []struct {
						Count int64 `json:"count"`
					}
					require.NoError(t, json.Unmarshal(response.Body.Bytes(), &got))
					require.Len(t, got, 1)
					require.EqualValues(t, 5, got[0].Count)
				})
			})
		}
	}
}

func TestSearchWindowMaintenanceHonorsCancellation(t *testing.T) {
	for _, handler := range []struct {
		name string
		call http.HandlerFunc
	}{{"domains", handleSearchDomains}, {"clients", handleSearchClients}} {
		t.Run(handler.name, func(t *testing.T) {
			require.NoError(t, storage.CloseDB())
			require.NoError(t, storage.InitDB(filepath.Join(t.TempDir(), "search-cancel.db")))
			defer func() { require.NoError(t, storage.CloseDB()) }()
			err := storage.WithWindowRollupUpdateContext(t.Context(), func() error {
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
				defer cancel()
				response := httptest.NewRecorder()
				handler.call(response, httptest.NewRequestWithContext(ctx, http.MethodGet, "/?range=7d&query=boundary", nil))
				require.Equal(t, http.StatusInternalServerError, response.Code)
				require.Contains(t, response.Body.String(), context.DeadlineExceeded.Error())

				return nil
			})
			require.NoError(t, err)
		})
	}
}
