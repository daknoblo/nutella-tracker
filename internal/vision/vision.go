// Package vision kapselt die Anbindung an ein Microsoft-Foundry-/Azure-OpenAI-
// Vision-Modell, das aus einem Foto den Gewichtswert einer Waage ausliest.
//
// Es werden keine Bilder gespeichert; das Foto wird nur für die einzelne
// Anfrage als Base64-Data-URI an das Modell übermittelt.
package vision

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// Config bündelt die Verbindungsdaten zum Vision-Modell. Der API-Key wird
// ausschließlich aus einer Umgebungsvariablen befüllt und nie persistiert.
type Config struct {
	Endpoint   string // z. B. https://<resource>.openai.azure.com
	APIKey     string // Secret, nur aus Env-Variable
	Model      string // Deployment-/Modellname (z. B. gpt-4o)
	APIVersion string // z. B. 2025-04-01-preview
}

// Enabled meldet, ob alle nötigen Verbindungsdaten vorhanden sind.
func (c Config) Enabled() bool {
	return c.Endpoint != "" && c.APIKey != "" && c.Model != ""
}

// Client ruft das Vision-Modell auf.
type Client struct {
	cfg  Config
	http *http.Client

	// Vom Dienst abgelehnte Parameter werden gemerkt, damit nur der erste
	// Aufruf den zusätzlichen Wiederholungsversuch benötigt.
	noTemperature atomic.Bool
	legacyTokens  atomic.Bool
}

// DefaultAPIVersion kennt max_completion_tokens und die Reasoning-Modelle.
const DefaultAPIVersion = "2025-04-01-preview"

// maxCompletionTokens lässt Reasoning-Modellen Platz für das Nachdenken, denn
// dessen Tokens zählen zum Limit. Ein zu kleiner Wert liefert eine leere Antwort.
const maxCompletionTokens = 2000

// New erzeugt einen Vision-Client mit sinnvollem HTTP-Timeout.
func New(cfg Config) *Client {
	if cfg.APIVersion == "" {
		cfg.APIVersion = DefaultAPIVersion
	}
	return &Client{
		cfg:  cfg,
		http: &http.Client{Timeout: 60 * time.Second},
	}
}

// Enabled meldet, ob der Client einsatzbereit konfiguriert ist.
func (c *Client) Enabled() bool {
	return c.cfg.Enabled()
}

// Das Modell wird angewiesen, ausschließlich JSON in dieser Form zu liefern.
type modelResult struct {
	Grams      *float64 `json:"grams"`
	Confidence *float64 `json:"confidence"`
}

const systemPrompt = `Du bist ein Assistent, der das angezeigte Gewicht einer ` +
	`digitalen Waage von einem Foto abliest. Auf dem Foto steht ein Nutella-Glas ` +
	`auf einer Küchen-/Personenwaage. Lies ausschließlich den auf dem Display ` +
	`angezeigten Zahlenwert ab und gib ihn in Gramm an. ` +
	`Wenn die Anzeige in Kilogramm ist (z. B. 0,97 kg), rechne in Gramm um (970). ` +
	`Antworte ausschließlich mit JSON der Form {"grams": <Zahl|null>, "confidence": <0..1>}. ` +
	`Wenn du den Wert nicht sicher erkennst, setze grams auf null.`

// chatRequest/-Response bilden die für uns relevanten Felder der
// Azure-OpenAI-Chat-Completions-API ab.
type chatRequest struct {
	Messages []chatMessage `json:"messages"`
	// Reasoning-Modelle lehnen max_tokens ab; ältere API-Versionen kennen
	// dagegen nur max_tokens.
	MaxCompletionTokens int `json:"max_completion_tokens,omitempty"`
	MaxTokens           int `json:"max_tokens,omitempty"`
	// Temperature entfällt für Modelle, die nur ihren Standardwert akzeptieren.
	Temperature    *float64        `json:"temperature,omitempty"`
	ResponseFormat *responseFormat `json:"response_format,omitempty"`
}

type responseFormat struct {
	Type string `json:"type"`
}

type chatMessage struct {
	Role    string        `json:"role"`
	Content []contentPart `json:"content"`
}

type contentPart struct {
	Type     string    `json:"type"`
	Text     string    `json:"text,omitempty"`
	ImageURL *imageURL `json:"image_url,omitempty"`
}

type imageURL struct {
	URL string `json:"url"`
}

type chatResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
		Param   string `json:"param"`
	} `json:"error"`
}

// RecognizeWeight schickt das Bild an das Vision-Modell und gibt das erkannte
// Gewicht in Gramm zurück. Ist kein Wert sicher erkennbar, wird ein Fehler
// zurückgegeben.
func (c *Client) RecognizeWeight(ctx context.Context, image []byte, contentType string) (float64, error) {
	if !c.Enabled() {
		return 0, errors.New("Vision-Erkennung ist nicht konfiguriert")
	}
	if len(image) == 0 {
		return 0, errors.New("kein Bild übergeben")
	}
	if contentType == "" {
		contentType = "image/jpeg"
	}

	dataURI := fmt.Sprintf("data:%s;base64,%s", contentType, base64.StdEncoding.EncodeToString(image))

	messages := []chatMessage{
		{Role: "system", Content: []contentPart{{Type: "text", Text: systemPrompt}}},
		{Role: "user", Content: []contentPart{
			{Type: "text", Text: "Welches Gewicht zeigt die Waage an?"},
			{Type: "image_url", ImageURL: &imageURL{URL: dataURI}},
		}},
	}

	url := fmt.Sprintf("%s/openai/deployments/%s/chat/completions?api-version=%s",
		strings.TrimRight(c.cfg.Endpoint, "/"), c.cfg.Model, c.cfg.APIVersion)

	// Ein Durchlauf pro abgelehntem Parameter (Temperatur, Token-Feld).
	var status int
	var cr chatResponse
	for attempt := 0; attempt < 3; attempt++ {
		var raw []byte
		var err error
		status, raw, err = c.post(ctx, url, messages)
		if err != nil {
			return 0, err
		}
		cr = chatResponse{}
		parseErr := json.Unmarshal(raw, &cr)
		if status == http.StatusBadRequest {
			switch {
			case !c.noTemperature.Load() && rejectsParam(cr, "temperature"):
				c.noTemperature.Store(true)
				continue
			case !c.legacyTokens.Load() && rejectsParam(cr, "max_completion_tokens"):
				c.legacyTokens.Store(true)
				continue
			}
		}
		if parseErr != nil {
			return 0, fmt.Errorf("Antwort parsen: %w", parseErr)
		}
		break
	}

	if status != http.StatusOK {
		if cr.Error != nil && cr.Error.Message != "" {
			return 0, fmt.Errorf("Vision-Dienst meldet Fehler: %s", cr.Error.Message)
		}
		return 0, fmt.Errorf("Vision-Dienst antwortete mit Status %d", status)
	}
	if len(cr.Choices) == 0 {
		return 0, errors.New("Vision-Dienst lieferte keine Antwort")
	}

	grams, err := parseGrams(cr.Choices[0].Message.Content)
	if err != nil {
		return 0, err
	}
	return grams, nil
}

// post sendet eine Anfrage und liefert Status und Antwort-Body.
func (c *Client) post(ctx context.Context, url string, messages []chatMessage) (int, []byte, error) {
	reqBody := chatRequest{
		Messages:       messages,
		ResponseFormat: &responseFormat{Type: "json_object"},
	}
	if c.legacyTokens.Load() {
		reqBody.MaxTokens = maxCompletionTokens
	} else {
		reqBody.MaxCompletionTokens = maxCompletionTokens
	}
	if !c.noTemperature.Load() && !isReasoningModel(c.cfg.Model) {
		zero := 0.0
		reqBody.Temperature = &zero
	}

	body, err := json.Marshal(reqBody)
	if err != nil {
		return 0, nil, fmt.Errorf("Anfrage serialisieren: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return 0, nil, fmt.Errorf("Anfrage erstellen: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("api-key", c.cfg.APIKey)

	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("Vision-Dienst nicht erreichbar: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return 0, nil, fmt.Errorf("Antwort lesen: %w", err)
	}
	return resp.StatusCode, raw, nil
}

// isReasoningModel erkennt Reasoning-Modelle (o-Serie, GPT-5.x, GPT-6.x), die
// keine eigene Temperatur akzeptieren. Unbekannte Modelle werden bei Ablehnung
// durch den Dienst automatisch ohne Temperatur wiederholt.
func isReasoningModel(model string) bool {
	m := strings.ToLower(model)
	if strings.HasPrefix(m, "gpt-5") || strings.HasPrefix(m, "gpt-6") {
		return !strings.HasPrefix(m, "gpt-5-chat") && !strings.HasPrefix(m, "gpt-chat")
	}
	return len(m) >= 2 && m[0] == 'o' && m[1] >= '0' && m[1] <= '9'
}

// rejectsParam meldet, ob der Dienst den Parameter als nicht unterstützt
// zurückweist, z. B. "Unsupported parameter: 'max_tokens' ..." oder
// "'temperature' does not support 0 with this model".
func rejectsParam(cr chatResponse, param string) bool {
	if cr.Error == nil {
		return false
	}
	msg := strings.ToLower(cr.Error.Message)
	if !strings.Contains(msg, param) && cr.Error.Param != param {
		return false
	}
	return strings.Contains(msg, "unsupported") || strings.Contains(msg, "not supported") ||
		strings.Contains(msg, "unrecognized") || strings.Contains(msg, "does not support")
}

// parseGrams extrahiert den Gewichtswert aus der (JSON-)Antwort des Modells.
func parseGrams(content string) (float64, error) {
	content = strings.TrimSpace(content)
	// Etwaige Markdown-Codefences entfernen.
	content = strings.TrimPrefix(content, "```json")
	content = strings.TrimPrefix(content, "```")
	content = strings.TrimSuffix(content, "```")
	content = strings.TrimSpace(content)

	var r modelResult
	if err := json.Unmarshal([]byte(content), &r); err != nil {
		// Fallback: erste Zahl aus dem Text ziehen.
		if v, ok := firstNumber(content); ok {
			return v, nil
		}
		return 0, fmt.Errorf("Antwort des Vision-Dienstes nicht verwertbar: %q", content)
	}
	if r.Grams == nil {
		return 0, errors.New("auf dem Foto wurde kein Gewicht erkannt")
	}
	if *r.Grams <= 0 {
		return 0, errors.New("erkanntes Gewicht ist nicht plausibel")
	}
	return *r.Grams, nil
}

// firstNumber liefert die erste im Text gefundene (Dezimal-)Zahl.
func firstNumber(s string) (float64, bool) {
	var b strings.Builder
	started := false
	for _, r := range s {
		if (r >= '0' && r <= '9') || (started && (r == '.' || r == ',')) {
			if r == ',' {
				b.WriteRune('.')
			} else {
				b.WriteRune(r)
			}
			started = true
			continue
		}
		if started {
			break
		}
	}
	if !started {
		return 0, false
	}
	v, err := strconv.ParseFloat(b.String(), 64)
	if err != nil {
		return 0, false
	}
	return v, true
}
