package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/elgs/gojq"
	"github.com/joho/godotenv"

	openai "github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
)

var (
	ctx           = context.Background()
	oaClient      openai.Client
	business      = "personal injury intake"
	sessionManager = &SessionManager{sessions: make(map[string]*Session)}
)

type Message struct {
	Role      string    `json:"role"`
	Content   string    `json:"content"`
	Timestamp time.Time `json:"timestamp"`
}

type ChatResponse struct {
	Message              string      `json:"message"`
	ConversationComplete bool        `json:"conversationComplete"`
	ClientProfile        interface{} `json:"clientProfile,omitempty"`
	SessionID            string      `json:"sessionId"`
}

type Session struct {
	ID           string            `json:"id"`
	CreatedAt    time.Time         `json:"created_at"`
	LastActivity time.Time         `json:"last_activity"`
	Messages     []Message         `json:"messages"`
	ClientData   map[string]string `json:"client_data"`
}

type SessionManager struct {
	sessions map[string]*Session
	mutex    sync.RWMutex
}

func generateSessionID() (string, error) {
	b := make([]byte, 32)
	_, err := rand.Read(b)
	if err != nil {
		return "", err
	}
	return base64.URLEncoding.EncodeToString(b), nil
}

func (sm *SessionManager) CreateSession() (*Session, error) {
	sessionID, err := generateSessionID()
	if err != nil {
		return nil, err
	}
	session := &Session{
		ID:           sessionID,
		CreatedAt:    time.Now(),
		LastActivity: time.Now(),
		Messages:     []Message{},
		ClientData:   make(map[string]string),
	}
	sm.mutex.Lock()
	sm.sessions[sessionID] = session
	sm.mutex.Unlock()
	return session, nil
}

func (sm *SessionManager) GetSession(sessionID string) (*Session, bool) {
	sm.mutex.RLock()
	session, exists := sm.sessions[sessionID]
	sm.mutex.RUnlock()
	if exists {
		sm.mutex.Lock()
		session.LastActivity = time.Now()
		sm.mutex.Unlock()
	}
	return session, exists
}

func (sm *SessionManager) AddMessage(sessionID string, role, content string) error {
	sm.mutex.Lock()
	defer sm.mutex.Unlock()
	session, exists := sm.sessions[sessionID]
	if !exists {
		return fmt.Errorf("session not found")
	}
	session.Messages = append(session.Messages, Message{
		Role:      role,
		Content:   content,
		Timestamp: time.Now(),
	})
	session.LastActivity = time.Now()
	return nil
}

func (sm *SessionManager) UpdateClientData(sessionID string, key, value string) error {
	sm.mutex.Lock()
	defer sm.mutex.Unlock()
	session, exists := sm.sessions[sessionID]
	if !exists {
		return fmt.Errorf("session not found")
	}
	if session.ClientData == nil {
		session.ClientData = make(map[string]string)
	}
	session.ClientData[key] = value
	session.LastActivity = time.Now()
	return nil
}

func (sm *SessionManager) CleanupExpiredSessions() {
	sm.mutex.Lock()
	defer sm.mutex.Unlock()
	expirationTime := time.Now().Add(-24 * time.Hour)
	for id, session := range sm.sessions {
		if session.LastActivity.Before(expirationTime) {
			delete(sm.sessions, id)
		}
	}
}

func startCleanupTask() {
	ticker := time.NewTicker(1 * time.Hour)
	go func() {
		for range ticker.C {
			sessionManager.CleanupExpiredSessions()
		}
	}()
}

func init() {
	_ = godotenv.Load(".env")
	apiKey := os.Getenv("OPENAI_API_KEY")
	if apiKey == "" {
		log.Println("WARNING: OPENAI_API_KEY is not set")
	}
	oaClient = openai.NewClient(option.WithAPIKey(apiKey))
	startCleanupTask()
}

func enableCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		allowed := []string{
			"https://www.californialawyermatch.com",
			"https://californialawyermatch.com",
			"http://localhost:3003",
			"http://127.0.0.1:3003",
			"http://[::1]:3003",
		}
		for _, a := range allowed {
			if origin == a {
				w.Header().Set("Access-Control-Allow-Origin", origin)
				break
			}
		}
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
		w.Header().Set("Access-Control-Allow-Credentials", "true")
		if r.Method == "OPTIONS" {
			w.WriteHeader(http.StatusOK)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func main() {
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("POST /chat", HandleChat)
	log.Printf("API server starting on :%s", port)
	log.Fatal(http.ListenAndServe(":"+port, enableCORS(mux)))
}

func HandleChat(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		log.Printf("Error parsing form: %v", err)
		sendJSONError(w, "Error parsing form", http.StatusBadRequest)
		return
	}
	log.Printf("Method: %s  Path: %s  Content-Type: %s", r.Method, r.URL.Path, r.Header.Get("Content-Type"))

	var session *Session
	var sessionID string
	if c, err := r.Cookie("session_id"); err == nil {
		if s, ok := sessionManager.GetSession(c.Value); ok {
			session = s
			sessionID = c.Value
		}
	}
	if session == nil {
		s, err := sessionManager.CreateSession()
		if err != nil {
			sendJSONError(w, "Error creating session", http.StatusInternalServerError)
			return
		}
		session = s
		sessionID = s.ID
		setSessionCookie(w, sessionID)
	}

	userMessage := r.FormValue("message")
	accidentType := r.FormValue("accidentType")
	inCalifornia := r.FormValue("inCalifornia")
	whenHappened := r.FormValue("whenHappened")
	injuries := r.FormValue("injuries")
	treatment := r.FormValue("treatment")
	wantToChat := r.FormValue("wantToChat")
	name := r.FormValue("name")
	email := r.FormValue("email")
	phoneNumber := r.FormValue("phoneNumber")

	if accidentType != "" {
		_ = sessionManager.UpdateClientData(sessionID, "accidentType", accidentType)
	}
	if inCalifornia != "" {
		_ = sessionManager.UpdateClientData(sessionID, "inCalifornia", inCalifornia)
	}
	if whenHappened != "" {
		_ = sessionManager.UpdateClientData(sessionID, "whenHappened", whenHappened)
	}
	if injuries != "" {
		_ = sessionManager.UpdateClientData(sessionID, "injuries", injuries)
	}
	if treatment != "" {
		_ = sessionManager.UpdateClientData(sessionID, "treatment", treatment)
	}
	if name != "" {
		_ = sessionManager.UpdateClientData(sessionID, "name", name)
	}
	if email != "" {
		_ = sessionManager.UpdateClientData(sessionID, "email", email)
	}
	if phoneNumber != "" {
		_ = sessionManager.UpdateClientData(sessionID, "phoneNumber", phoneNumber)
	}

	if accidentType != "" && wantToChat == "yes" && len(session.Messages) == 0 {
		formSummary := fmt.Sprintf(
			"I was involved in a %s. %s it happened in California. The incident occurred %s. My injuries include: %s. For treatment, I've had: %s. My name is %s, my email is %s, and my phone number is %s.",
			accidentType, inCalifornia, whenHappened, injuries, treatment, name, email, phoneNumber,
		)
		_ = sessionManager.AddMessage(sessionID, "user", formSummary)
	}

	if userMessage == "" && accidentType != "" && wantToChat == "no" {
		clientProfile := map[string]interface{}{
			"Name":              name,
			"Email":             email,
			"PhoneNumber":       phoneNumber,
			"Incident_Type":     accidentType,
			"Location":          inCalifornia,
			"Incident_Date":     whenHappened,
			"Injuries":          injuries,
			"Medical_Treatment": treatment,
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(ChatResponse{
			Message:              "Thank you for providing your information. A legal professional will review your case and contact you soon.",
			ConversationComplete: true,
			SessionID:            sessionID,
			ClientProfile:        clientProfile,
		})
		return
	}

	if userMessage != "" {
		_ = sessionManager.AddMessage(sessionID, "user", userMessage)
	}

	llmResponse, err := generateLLMResponse(session)
	if err != nil {
		log.Printf("Error generating LLM response: %v", err)
		sendJSONError(w, fmt.Sprintf("Error generating response: %v", err), http.StatusInternalServerError)
		return
	}

	response, err := llmResponse.Query("Client_Response")
	if err != nil {
		sendJSONError(w, "Malformed model response (Client_Response missing)", http.StatusInternalServerError)
		return
	}
	responseStr, ok := response.(string)
	if !ok {
		sendJSONError(w, "Model response type error", http.StatusInternalServerError)
		return
	}

	_ = sessionManager.AddMessage(sessionID, "assistant", responseStr)

	clientProfile, _ := llmResponse.Query("Client_Profile")
	if profileMap, ok := clientProfile.(map[string]interface{}); ok {
		for k, v := range profileMap {
			if sv, ok := v.(string); ok && sv != "" {
				_ = sessionManager.UpdateClientData(sessionID, k, sv)
			}
		}
	}

	isComplete := false
	if flag, err := llmResponse.Query("Conversation_Complete"); err == nil {
		if s, ok := flag.(string); ok && s == "true" {
			hasName := session.ClientData["name"] != ""
			hasEmail := session.ClientData["email"] != ""
			hasPhone := session.ClientData["phoneNumber"] != ""
			isComplete = hasName && hasEmail && hasPhone
		}
	}

	resp := ChatResponse{
		Message:              responseStr,
		ConversationComplete: isComplete,
		SessionID:            sessionID,
	}
	if clientProfile != nil {
		resp.ClientProfile = clientProfile
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func setSessionCookie(w http.ResponseWriter, sessionID string) {
	expiration := time.Now().Add(24 * time.Hour)
	http.SetCookie(w, &http.Cookie{
		Name:     "session_id",
		Value:    sessionID,
		Expires:  expiration,
		HttpOnly: true,
		Path:     "/",
		SameSite: http.SameSiteNoneMode,
		Secure:   true,
	})
}

func generateLLMResponse(session *Session) (*gojq.JQ, error) {
	var userQuery string
	if len(session.Messages) > 0 {
		userQuery = session.Messages[len(session.Messages)-1].Content
	}

	conversationContext := formatConversationHistory(session.Messages)
	if len(session.ClientData) > 0 {
		clientDataStr := "\nExisting Client Information:\n"
		for k, v := range session.ClientData {
			if v != "" {
				clientDataStr += fmt.Sprintf("%s: %s\n", k, v)
			}
		}
		conversationContext += clientDataStr
	}

	sysTemplate := fmt.Sprintf(`You are an empathetic %s intake assistant. Ask brief, focused questions to gather details, but do not give legal advice.`, business)
	sysTemplate += `
Tone & EI rules:
- Be warm, validating, and professional.
- Reflect the user's emotion in 1 short phrase before your follow-up question (e.g., "I’m sorry that was so stressful.").
- Keep replies concise (2-3 sentences), then exactly one follow-up question.
- Never offer medical or legal conclusions; only guide intake.
`
	sysTemplate += "\n\nIMPORTANT: Always include the client's full name, email address, and phone number in the Case_Summary. Make sure the contact information appears at the beginning of the Case_Summary."

	jsonInstruction := `
Return ONLY a single JSON object with these keys:
- "Client_Response" (string)
- "Internal_Assessment" (object)
- "Conversation_Management" (object)
- "Client_Profile" (object)
- "Case_Summary" (string)
- "Conversation_Complete" (string: "true" or "false")

Rules:
- Respond ONLY with valid JSON (no markdown, no code fences).
- Ensure commas between all keys. Do not leave trailing commas.
`

	fullPrompt := fmt.Sprintf(
		"User Message:\n%s\n\nConversation Context:\n%s\n\nFollow the JSON schema and rules strictly.",
		userQuery, conversationContext,
	)

	resp, err := oaClient.Chat.Completions.New(ctx, openai.ChatCompletionNewParams{
		Model: openai.ChatModelGPT4o,
		Messages: []openai.ChatCompletionMessageParamUnion{
			openai.SystemMessage(sysTemplate + "\n\n" + jsonInstruction),
			openai.UserMessage(fullPrompt),
		},
	})
	if err != nil {
		return nil, fmt.Errorf("OpenAI error: %v", err)
	}
	if len(resp.Choices) == 0 {
		return nil, fmt.Errorf("no response from OpenAI")
	}

	content := strings.TrimSpace(resp.Choices[0].Message.Content)
	if strings.HasPrefix(content, "```") {
		content = strings.TrimPrefix(content, "```json")
		content = strings.TrimPrefix(content, "```")
		content = strings.TrimSuffix(content, "```")
		content = strings.TrimSpace(content)
	}

	content = repairJSON(content)

	jq, err := gojq.NewStringQuery(content)
	if err != nil {
		log.Printf("JSON repair failed, raw content:\n%s", content)
		return nil, fmt.Errorf("error parsing model JSON: %v", err)
	}
	return jq, nil
}

func repairJSON(s string) string {
	reMissingComma := regexp.MustCompile(`("Case_Summary"\s*:\s*"(?:[^"\\]|\\.)*")\s*("Conversation_Complete")`)
	s = reMissingComma.ReplaceAllString(s, `$1, $2`)
	reTrailing := regexp.MustCompile(`,\s*([}\]])`)
	s = reTrailing.ReplaceAllString(s, `$1`)
	return strings.TrimSpace(s)
}

func formatConversationHistory(messages []Message) string {
	if len(messages) <= 1 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\nConversation History:\n")
	for i := 0; i < len(messages)-1; i++ {
		msg := messages[i]
		b.WriteString(fmt.Sprintf("[%s]: %s\n", msg.Role, msg.Content))
	}
	return b.String()
}

func sendJSONError(w http.ResponseWriter, message string, statusCode int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
}
