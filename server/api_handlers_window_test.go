package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mia0x75/brolly/storage"
	"github.com/stretchr/testify/require"
)

func TestLongWindowBoundsAtNoon(t *testing.T) {
	now := time.Date(2026, time.June, 30, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		window string
		days   int
		step   time.Duration
	}{
		{"7d", 7, time.Hour},
		{"30d", 30, 4 * time.Hour},
	} {
		t.Run(tc.window, func(t *testing.T) {
			_, start, end := topWindowBounds(now, tc.window)
			midnight := now.Add(-12 * time.Hour)
			require.Equal(t, midnight.AddDate(0, 0, 1-tc.days).Unix(), start)
			require.Equal(t, midnight.Unix(), end)
			require.Equal(t, now.AddDate(0, 0, -tc.days).Add(tc.step), trendAxisStart(now, trendSpecFor(tc.window)))
		})
	}
}

func TestQueryTypesWindowAcrossMidnightDST(t *testing.T) {
	const childFlag = "BROLLY_TEST_QUERY_TYPES_MIDNIGHT_DST"
	if os.Getenv(childFlag) != "1" {
		// The handler reads the process-local timezone, so isolate it from other tests.
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestQueryTypesWindowAcrossMidnightDST$")
		cmd.Env = append(os.Environ(), childFlag+"=1", "TZ=America/Santiago")
		output, err := cmd.CombinedOutput()
		require.NoError(t, ctx.Err(), "%s", output)
		require.NoError(t, err, "%s", output)

		return
	}

	for _, tc := range []struct {
		name, granularity string
		month             time.Month
		day, days         int
	}{
		{"7d", storage.GranularityWindow7d, time.September, 12, 7},
		{"30d", storage.GranularityWindow30d, time.October, 5, 30},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				target := time.Date(2026, tc.month, tc.day, 0, 30, 0, 0, time.Local)
				time.Sleep(time.Until(target))
				require.NoError(t, storage.CloseDB())
				require.NoError(t, storage.InitDB(filepath.Join(t.TempDir(), "midnight-dst.db")))
				defer func() { require.NoError(t, storage.CloseDB()) }()
				batch, err := storage.NewBatch()
				require.NoError(t, err)
				defer storage.RollbackBatch(batch)
				for _, entry := range []struct {
					queryType string
					day       int
					count     uint64
				}{{"A", 5, 10}, {"AAAA", 6, 1}} {
					bucket := storage.DayBucket(time.Date(2026, time.September, entry.day, 12, 0, 0, 0, time.Local))
					delta := storage.MetricsDelta{Total: entry.count}
					require.NoError(t, storage.UpsertMetrics(batch, []storage.MetricInput{
						{
							Dimension: storage.DimensionQueryType, Granularity: storage.GranularityDay,
							BucketStart: bucket, Entity: entry.queryType, Delta: delta,
						},
						{
							Dimension: storage.DimensionDomain, Granularity: storage.GranularityDay,
							BucketStart: bucket, Entity: "boundary.example", Delta: delta,
						},
					}))
				}
				require.NoError(t, storage.CommitBatch(batch))
				response := httptest.NewRecorder()
				handleQueryTypesBreakdown(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet,
					"/?days="+strconv.Itoa(tc.days), nil))
				require.Equal(t, http.StatusOK, response.Code)
				var got []QueryTypeEntry
				require.NoError(t, json.Unmarshal(response.Body.Bytes(), &got))
				require.Equal(t, []QueryTypeEntry{{Type: "AAAA", Count: 1, Percentage: 100}}, got)
				require.NoError(t, storage.MaintainWindowRollups(time.Now()))
				top, err := storage.GetTopEntities(storage.DimensionDomain, tc.granularity, 0, 0)
				require.NoError(t, err)
				require.Len(t, top, 1)
				require.EqualValues(t, 1, top[0].Total)
			})
		})
	}
}

func TestSearchWindowDoesNotWaitForMaintenanceAcrossMidnight(t *testing.T) {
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
					time.Sleep(2 * time.Second)
					require.NotEqual(t, storage.DayBucket(previous), storage.DayBucket(time.Now()))
					synctest.Wait()
					select {
					case <-finished:
					default:
						t.Fatal("search waited for the writer semaphore")
					}
					<-finished
					require.Equal(t, http.StatusOK, response.Code)
					var got []struct {
						Count int64 `json:"count"`
					}
					require.NoError(t, json.Unmarshal(response.Body.Bytes(), &got))
					require.Len(t, got, 1)
					require.EqualValues(t, 15, got[0].Count)
					response = httptest.NewRecorder()
					handler(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet,
						"/?range="+window.name+"&query=boundary", nil))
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
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				response := httptest.NewRecorder()
				handler.call(response, httptest.NewRequestWithContext(ctx, http.MethodGet, "/?range=7d&query=boundary", nil))
				require.Equal(t, http.StatusInternalServerError, response.Code)
				require.Contains(t, response.Body.String(), context.Canceled.Error())

				return nil
			})
			require.NoError(t, err)
		})
	}
}
