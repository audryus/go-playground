package main

import (
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/audryus/resili7/breaker"
	"github.com/audryus/resili7/limiter"
	"github.com/audryus/resili7/retry"
	"github.com/audryus/resili7/rhttp"
)

func main() {
	mux := http.NewServeMux()
	mux.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		w.Write([]byte("okay"))
	}))
	go http.ListenAndServe(":8090", mux)

	l := limiter.NewLimiter(limiter.WithInitialLimit(1000000))
	cb := breaker.NewBreaker()

	budget := retry.NewBudget(0.5)
	for range 25 {
		budget.RecordSuccess()
	}

	// aguarda o mux subir antes de disparar a requisição
	time.Sleep(100 * time.Millisecond)

	client, _ := rhttp.NewClient(rhttp.Pipeline{
		HttpClient: http.DefaultClient,
		Timeout:    rhttp.NewTimeoutMiddleware(1 * time.Second),
		Retry: rhttp.NewRetryMiddleware(&retry.RetryPolicy[*http.Response]{
			MaxAttempts: 2,
			Backoff:     retry.ExponentialBackoff,
			ShouldRetry: rhttp.ShouldRetryDefault,
			Budget:      budget,
			TryDeadline: 1 * time.Second,
		}),
		Hedge:          rhttp.NewHedgeMiddleware(100*time.Millisecond, 2),
		Limiter:        rhttp.NewLimiterMiddleware(l),
		CircuitBreaker: rhttp.NewBreakerMiddleware(cb),
		Classifier:     rhttp.NewClassifierMiddleware(),
	})

	req, _ := http.NewRequest(http.MethodGet, "http://localhost:8090", nil)

	resp, err := client.Do(req)

	if err != nil {
		fmt.Println("Something wrong", err, err.Error())
	} else {
		fmt.Printf("Response: %+v\n", resp)

		if resp.Body == nil {
			fmt.Println("Body é nil - mock incompleto")
			return
		}
		defer resp.Body.Close()
		// Read the body into a byte slice
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			fmt.Println(err)
			return
		}
		fmt.Printf("Response body: %+v\n", string(body))
	}
}
