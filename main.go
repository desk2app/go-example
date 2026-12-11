package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// --- desk2app client (stdlib only) ---

var (
	apiURL = getenv("DESK2APP_API_URL", "https://desk2app.digeo.nl")
	apiKey = os.Getenv("DESK2APP_API_KEY") // server secret, never in frontend code
	client = &http.Client{Timeout: 10 * time.Second}
)

type APIError struct {
	Status int
	Code   string
}

func (e *APIError) Error() string { return fmt.Sprintf("desk2app: %d %s", e.Status, e.Code) }

func call(method, path string, payload any) (map[string]any, error) {
	var body io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, apiURL+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	var data map[string]any
	_ = json.NewDecoder(res.Body).Decode(&data)
	if res.StatusCode >= 400 {
		code := "http_error"
		if e, ok := data["error"].(map[string]any); ok {
			if c, ok := e["code"].(string); ok {
				code = c
			}
		}
		return nil, &APIError{res.StatusCode, code}
	}
	return data, nil
}

// verifyWebhook checks the desk2app-signature header: t=<unix>,v1=<hex HMAC-SHA256 of "<t>.<raw body>">.
func verifyWebhook(raw []byte, header, secret string, tolerance time.Duration) (map[string]any, error) {
	var t int64
	var v1 string
	for _, part := range strings.Split(header, ",") {
		k, v, _ := strings.Cut(strings.TrimSpace(part), "=")
		switch k {
		case "t":
			t, _ = strconv.ParseInt(v, 10, 64)
		case "v1":
			v1 = v
		}
	}
	if t == 0 || math.Abs(float64(time.Now().Unix()-t)) > tolerance.Seconds() {
		return nil, fmt.Errorf("stale or missing timestamp")
	}
	mac := hmac.New(sha256.New, []byte(secret))
	fmt.Fprintf(mac, "%d.", t)
	mac.Write(raw)
	expected := hex.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(expected), []byte(v1)) {
		return nil, fmt.Errorf("bad signature")
	}
	var event map[string]any
	return event, json.Unmarshal(raw, &event)
}

// --- your app ---

type User struct{ ID, Name string }

// Replace with your own auth (session, JWT...). desk2app only needs a stable user id.
func currentUser(r *http.Request) User { return User{ID: "demo-user", Name: "Demo user"} }

func writeJSON(w http.ResponseWriter, v any, err error) {
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) {
			http.Error(w, apiErr.Code, http.StatusBadGateway)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func pair(w http.ResponseWriter, r *http.Request) {
	u := currentUser(r)
	link, err := call("POST", "/v1/pairing-tokens", map[string]any{"userId": u.ID, "displayName": u.Name})
	writeJSON(w, link, err) // {"code", "url", "expiresAt"}
}

type Order struct {
	ID       int    `json:"id"`
	OwnerID  string `json:"ownerId"`
	Total    string `json:"total"`
	Customer string `json:"customer"`
}

func createOrder(w http.ResponseWriter, r *http.Request) {
	var o Order
	if err := json.NewDecoder(r.Body).Decode(&o); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	// save the order in your database first
	_, err := call("POST", "/v1/notifications", map[string]any{
		"userId":    o.OwnerID,
		"title":     fmt.Sprintf("New order #%d", o.ID),
		"body":      fmt.Sprintf("€%s from %s", o.Total, o.Customer),
		"deepLink":  fmt.Sprintf("/orders/%d", o.ID),
		"dedupeKey": fmt.Sprintf("order-%d", o.ID),
	})
	writeJSON(w, map[string]bool{"ok": true}, err)
}

func sendQuote(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	approval, err := call("POST", "/v1/approvals", map[string]any{
		"userId":   currentUser(r).ID,
		"title":    fmt.Sprintf("Send quote %s?", id),
		"body":     "€1,250 excl. VAT to Acme BV",
		"deepLink": "/quotes/" + id,
	})
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	writeJSON(w, map[string]any{"approvalId": approval["id"]}, nil) // save it with the quote
}

func webhook(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20)) // the raw body, before any JSON decoding
	if err != nil {
		http.Error(w, "read error", http.StatusBadRequest)
		return
	}
	event, err := verifyWebhook(raw, r.Header.Get("desk2app-signature"), os.Getenv("DESK2APP_WEBHOOK_SECRET"), 5*time.Minute)
	if err != nil {
		http.Error(w, "Invalid signature", http.StatusBadRequest)
		return
	}
	data, _ := event["data"].(map[string]any)
	if event["type"] == "approval.decided" && data["decision"] == "approve" {
		log.Println("approved", data["approvalId"]) // send the quote
	}
	w.Write([]byte("ok"))
}

func main() {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /desk2app/pair", pair)
	mux.HandleFunc("POST /orders", createOrder)
	mux.HandleFunc("POST /quotes/{id}/send", sendQuote)
	mux.HandleFunc("POST /desk2app/webhook", webhook)
	addr := ":" + getenv("PORT", "8080")
	log.Println("listening on", addr)
	log.Fatal(http.ListenAndServe(addr, mux))
}

func getenv(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
