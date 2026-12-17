package vision

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestParseGrams(t *testing.T) {
	cases := []struct {
		name    string
		input   string
		want    float64
		wantErr bool
	}{
		{"reines json", `{"grams": 970, "confidence": 0.9}`, 970, false},
		{"json mit codefence", "```json\n{\"grams\": 985.5}\n```", 985.5, false},
		{"null grams", `{"grams": null}`, 0, true},
		{"negativ", `{"grams": -5}`, 0, true},
		{"freitext fallback", "Das Gewicht beträgt 942 g.", 942, false},
		{"kein wert", "kein Display erkennbar", 0, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := parseGrams(c.input)
			if (err != nil) != c.wantErr {
				t.Fatalf("err = %v, wantErr = %v", err, c.wantErr)
			}
			if !c.wantErr && math.Abs(got-c.want) > 1e-9 {
				t.Fatalf("got = %v, want %v", got, c.want)
			}
		})
	}
}

func TestConfigEnabled(t *testing.T) {
	if (Config{}).Enabled() {
		t.Error("leere Config sollte nicht enabled sein")
	}
	full := Config{Endpoint: "https://x", APIKey: "k", Model: "gpt-4o"}
	if !full.Enabled() {
		t.Error("vollständige Config sollte enabled sein")
	}
}

func TestFirstNumber(t *testing.T) {
	v, ok := firstNumber("ca. 12,5 kg")
	if !ok || math.Abs(v-12.5) > 1e-9 {
		t.Fatalf("firstNumber = %v, %v; erwartet 12.5, true", v, ok)
	}
}

// mockService liefert den Request-Body jedes Aufrufs an reject; dessen
// Rückgabewert (nicht leer) wird als 400-Fehlermeldung ausgegeben.
func mockService(t *testing.T, reject func(body map[string]any) string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("Body nicht lesbar: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		if msg := reject(body); msg != "" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprintf(w, `{"error":{"message":%q}}`, msg)
			return
		}
		_, _ = fmt.Fprint(w, `{"choices":[{"message":{"content":"{\"grams\": 970}"}}]}`)
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func recognize(t *testing.T, srv *httptest.Server, model string) (float64, error) {
	t.Helper()
	c := New(Config{Endpoint: srv.URL, APIKey: "k", Model: model})
	return c.RecognizeWeight(context.Background(), []byte("img"), "image/jpeg")
}

func TestRecognizeWeightTokenFieldAndTemperature(t *testing.T) {
	cases := []struct {
		model    string
		wantTemp bool
	}{
		{"gpt-4o", true},
		{"gpt-6.3-astra", false},
		{"gpt-5.5", false},
		{"o4-mini", false},
	}
	for _, c := range cases {
		t.Run(c.model, func(t *testing.T) {
			var got map[string]any
			srv, calls := mockService(t, func(body map[string]any) string {
				got = body
				return ""
			})
			grams, err := recognize(t, srv, c.model)
			if err != nil || grams != 970 {
				t.Fatalf("grams = %v, err = %v", grams, err)
			}
			if calls.Load() != 1 {
				t.Errorf("Aufrufe = %d, erwartet 1", calls.Load())
			}
			if got["max_completion_tokens"] != float64(maxCompletionTokens) {
				t.Errorf("max_completion_tokens = %v", got["max_completion_tokens"])
			}
			if _, ok := got["max_tokens"]; ok {
				t.Error("max_tokens darf nicht gesendet werden")
			}
			if _, ok := got["temperature"]; ok != c.wantTemp {
				t.Errorf("temperature gesendet = %v, erwartet %v", ok, c.wantTemp)
			}
			if got["response_format"] == nil {
				t.Error("response_format fehlt")
			}
		})
	}
}

func TestRecognizeWeightRetriesWithoutRejectedTemperature(t *testing.T) {
	srv, calls := mockService(t, func(body map[string]any) string {
		if _, ok := body["temperature"]; ok {
			return "Unsupported value: 'temperature' does not support 0 with this model. Only the default (1) value is supported."
		}
		return ""
	})
	c := New(Config{Endpoint: srv.URL, APIKey: "k", Model: "my-custom-deployment"})
	for i := 0; i < 2; i++ {
		if grams, err := c.RecognizeWeight(context.Background(), []byte("img"), ""); err != nil || grams != 970 {
			t.Fatalf("grams = %v, err = %v", grams, err)
		}
	}
	// Erster Aufruf: 2 Requests, zweiter Aufruf nutzt die gemerkte Ablehnung.
	if calls.Load() != 3 {
		t.Errorf("Aufrufe = %d, erwartet 3", calls.Load())
	}
}

func TestRecognizeWeightFallsBackToMaxTokens(t *testing.T) {
	srv, calls := mockService(t, func(body map[string]any) string {
		if _, ok := body["max_completion_tokens"]; ok {
			return "Unrecognized request argument supplied: max_completion_tokens"
		}
		return ""
	})
	grams, err := recognize(t, srv, "gpt-4o")
	if err != nil || grams != 970 {
		t.Fatalf("grams = %v, err = %v", grams, err)
	}
	if calls.Load() != 2 {
		t.Errorf("Aufrufe = %d, erwartet 2", calls.Load())
	}
}

func TestRecognizeWeightReportsServiceError(t *testing.T) {
	srv, calls := mockService(t, func(map[string]any) string { return "Zugriff verweigert" })
	if _, err := recognize(t, srv, "gpt-4o"); err == nil {
		t.Fatal("Fehler erwartet")
	}
	if calls.Load() != 1 {
		t.Errorf("Aufrufe = %d, erwartet 1", calls.Load())
	}
}
