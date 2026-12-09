package handler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"weathertracker/internal/domain"
	"weathertracker/internal/handler"
	"weathertracker/internal/repository/memory"
	"weathertracker/internal/service"
)

func newLoadRouter(tb testing.TB) (http.Handler, string, []int64) {
	tb.Helper()

	users := memory.NewUserStore()
	catalog := memory.NewLocationStore()
	saved := memory.NewSavedLocationStore()
	profiles := memory.NewWindsurfProfileStore()

	auth := service.NewAuthService(users, "load-test-secret", time.Hour)

	geocoder := geocoderFn(func(_ context.Context, _ string, _ int) ([]domain.Location, error) {
		return []domain.Location{{Name: "Berlin", Latitude: 52.52, Longitude: 13.41, CountryCode: "DE"}}, nil
	})

	provider := providerFn(func(_ context.Context, lat, _ float64, _ int) (domain.WeatherSnapshot, error) {
		current := domain.CurrentWeather{Temperature: 18, WindSpeed: 3, WeatherCode: 0, Condition: "Clear sky"}
		if lat < 45 {
			current = domain.CurrentWeather{Temperature: 23, WindSpeed: 3, WeatherCode: 0, Condition: "Clear sky"}
		}
		hours := make([]domain.HourlyForecast, 0, 12)
		now := time.Now().UTC().Truncate(time.Hour)
		for i := 0; i < 12; i++ {
			hours = append(hours, domain.HourlyForecast{
				Time:                     now.Add(time.Duration(i) * time.Hour),
				Temperature:              19,
				PrecipitationProbability: 10,
				WindSpeed:                4,
				WindDirection:            90,
				WindGusts:                6,
			})
		}
		return domain.WeatherSnapshot{Current: current, Hourly: hours, FetchedAt: time.Now().UTC()}, nil
	})

	locSvc := service.NewLocationService(geocoder, catalog, saved)
	rankSvc := service.NewRankingService(catalog, provider, 5*time.Minute)
	wsSvc := service.NewWindsurfService(profiles, saved, catalog, provider, 5*time.Minute)
	actSvc := service.NewActivityService(catalog, saved, provider, 5*time.Minute)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	router := handler.NewRouter(handler.Deps{
		Auth:           auth,
		Locations:      locSvc,
		Ranking:        rankSvc,
		Windsurf:       wsSvc,
		Activity:       actSvc,
		AllowedOrigins: []string{"http://localhost:5173"},
		Logger:         logger,
	})

	user, token, err := auth.Register(context.Background(), "load@example.com", "load-test-password-123")
	if err != nil {
		tb.Fatalf("register load user: %v", err)
	}

	berlin, err := locSvc.AddSaved(context.Background(), user.ID, service.AddSavedInput{
		Name:        "Berlin",
		Latitude:    52.52,
		Longitude:   13.41,
		CountryCode: "DE",
	})
	if err != nil {
		tb.Fatalf("seed Berlin: %v", err)
	}

	madrid, err := locSvc.AddSaved(context.Background(), user.ID, service.AddSavedInput{
		Name:        "Madrid",
		Latitude:    40.41,
		Longitude:   -3.70,
		CountryCode: "ES",
	})
	if err != nil {
		tb.Fatalf("seed Madrid: %v", err)
	}

	return router, token, []int64{berlin.LocationID, madrid.LocationID}
}

func doLoadRequest(router http.Handler, method, path, token string, payload []byte) int {
	var body io.Reader
	if payload != nil {
		body = bytes.NewReader(payload)
	}
	req := httptest.NewRequest(method, path, body)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec.Code
}

func TestLoad_ConcurrentRequests(t *testing.T) {
	router, token, locIDs := newLoadRouter(t)

	rankPayload, err := json.Marshal(map[string]any{
		"locationIds": locIDs,
		"criteria": map[string]any{
			"temperature":   map[string]any{"enabled": true, "weight": 1.0, "min": 18.0, "max": 26.0, "ideal": 22.0},
			"precipitation": map[string]any{"enabled": true, "weight": 1.0, "maxProbability": 20.0},
			"wind":          map[string]any{"enabled": true, "weight": 0.5, "min": 1.0, "max": 6.0},
		},
	})
	if err != nil {
		t.Fatalf("marshal rank payload: %v", err)
	}

	activityPayload, err := json.Marshal(map[string]any{
		"city":          map[string]any{"name": "Berlin", "latitude": 52.52, "longitude": 13.41, "countryCode": "DE"},
		"date":          time.Now().UTC().Format("2006-01-02"),
		"activity":      "running",
		"durationHours": 1,
		"conditions":    map[string]any{"tempMin": 5.0, "tempMax": 25.0, "maxPrecipitationProbability": 30.0, "maxWindSpeed": 10.0},
	})
	if err != nil {
		t.Fatalf("marshal activity payload: %v", err)
	}

	const workers = 100
	const requestsPerWorker = 100
	totalRequests := workers * requestsPerWorker

	var failed atomic.Int64
	var wg sync.WaitGroup
	start := time.Now()

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for i := 0; i < requestsPerWorker; i++ {
				var code int
				if (workerID+i)%2 == 0 {
					code = doLoadRequest(router, http.MethodPost, "/api/v1/weather/rank", token, rankPayload)
				} else {
					code = doLoadRequest(router, http.MethodPost, "/api/v1/activity/recommendations", token, activityPayload)
				}
				if code != http.StatusOK {
					failed.Add(1)
				}
			}
		}(w)
	}

	wg.Wait()
	elapsed := time.Since(start)

	if f := failed.Load(); f > 0 {
		t.Fatalf("load test failed: %d/%d requests returned non-200 status", f, totalRequests)
	}

	rps := float64(totalRequests) / elapsed.Seconds()
	t.Logf("Concurrent load test: %d requests (%d workers) completed in %v (%.2f req/s)", totalRequests, workers, elapsed, rps)
}

func TestLoad_BreakingPoint(t *testing.T) {
	router, token, locIDs := newLoadRouter(t)

	srv := httptest.NewServer(router)
	defer srv.Close()

	payload, err := json.Marshal(map[string]any{
		"locationIds": locIDs,
		"criteria": map[string]any{
			"temperature":   map[string]any{"enabled": true, "weight": 1.0, "min": 18.0, "max": 26.0, "ideal": 22.0},
			"precipitation": map[string]any{"enabled": true, "weight": 1.0, "maxProbability": 20.0},
			"wind":          map[string]any{"enabled": true, "weight": 0.5, "min": 1.0, "max": 6.0},
		},
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}

	client := &http.Client{
		Timeout: 500 * time.Millisecond,
		Transport: &http.Transport{
			DisableKeepAlives: true,
		},
	}

	stages := []int{100, 300, 600, 1200, 2500, 5000}
	breakingPointFound := false

	for _, concurrency := range stages {
		var okCount atomic.Int64
		var failCount atomic.Int64
		var errOnce sync.Once
		var firstErr string
		var wg sync.WaitGroup

		start := time.Now()
		for w := 0; w < concurrency; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				req, reqErr := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/weather/rank", bytes.NewReader(payload))
				if reqErr != nil {
					failCount.Add(1)
					errOnce.Do(func() { firstErr = reqErr.Error() })
					return
				}
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Authorization", "Bearer "+token)

				resp, doErr := client.Do(req)
				if doErr != nil {
					failCount.Add(1)
					errOnce.Do(func() { firstErr = doErr.Error() })
					return
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()

				if resp.StatusCode == http.StatusOK {
					okCount.Add(1)
				} else {
					failCount.Add(1)
					errOnce.Do(func() { firstErr = fmt.Sprintf("HTTP %d", resp.StatusCode) })
				}
			}()
		}
		wg.Wait()
		elapsed := time.Since(start)

		okN := okCount.Load()
		failN := failCount.Load()
		errRate := float64(failN) / float64(concurrency) * 100.0
		rps := float64(concurrency) / elapsed.Seconds()

		t.Logf("Stage concurrency=%d | ok=%d | failed=%d | errRate=%.2f%% | elapsed=%v | rps=%.2f",
			concurrency, okN, failN, errRate, elapsed, rps)

		if failN > 0 {
			t.Logf("Breaking point reached at %d simultaneous TCP requests (errRate=%.2f%%, sample error: %s)",
				concurrency, errRate, firstErr)
			breakingPointFound = true
			break
		}
	}

	if !breakingPointFound {
		t.Logf("No breaking point reached up to %d simultaneous TCP requests (0%% errors)", stages[len(stages)-1])
	}
}

func BenchmarkLoad_WeatherRank(b *testing.B) {
	router, token, locIDs := newLoadRouter(b)

	payload, err := json.Marshal(map[string]any{
		"locationIds": locIDs,
		"criteria": map[string]any{
			"temperature":   map[string]any{"enabled": true, "weight": 1.0, "min": 18.0, "max": 26.0, "ideal": 22.0},
			"precipitation": map[string]any{"enabled": true, "weight": 1.0, "maxProbability": 20.0},
			"wind":          map[string]any{"enabled": true, "weight": 0.5, "min": 1.0, "max": 6.0},
		},
	})
	if err != nil {
		b.Fatalf("marshal payload: %v", err)
	}

	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if code := doLoadRequest(router, http.MethodPost, "/api/v1/weather/rank", token, payload); code != http.StatusOK {
				b.Fatalf("unexpected status %d", code)
			}
		}
	})
}

func BenchmarkLoad_ActivityRecommendations(b *testing.B) {
	router, token, _ := newLoadRouter(b)

	payload, err := json.Marshal(map[string]any{
		"city":          map[string]any{"name": "Berlin", "latitude": 52.52, "longitude": 13.41, "countryCode": "DE"},
		"date":          time.Now().UTC().Format("2006-01-02"),
		"activity":      "running",
		"durationHours": 1,
		"conditions":    map[string]any{"tempMin": 5.0, "tempMax": 25.0, "maxPrecipitationProbability": 30.0, "maxWindSpeed": 10.0},
	})
	if err != nil {
		b.Fatalf("marshal payload: %v", err)
	}

	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if code := doLoadRequest(router, http.MethodPost, "/api/v1/activity/recommendations", token, payload); code != http.StatusOK {
				b.Fatalf("unexpected status %d", code)
			}
		}
	})
}

func BenchmarkLoad_LocationSearch(b *testing.B) {
	router, _, _ := newLoadRouter(b)

	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if code := doLoadRequest(router, http.MethodGet, "/api/v1/locations/search?q=Berlin", "", nil); code != http.StatusOK {
				b.Fatalf("unexpected status %d", code)
			}
		}
	})
}
