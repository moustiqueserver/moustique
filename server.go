package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/ioutil"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// BrokerManager manages per-user broker instances
type BrokerManager struct {
	brokers            map[string]*Broker
	mu                 sync.RWMutex
	logger             *log.Logger
	dataDir            string
	defaultBroker      *Broker
	systemEventsBroker *Broker
	ctx                context.Context
	fail2banJail       string
	fail2banLevel      string
	neverBan           *neverBanList
	// clientInactiveTimeout is how long an HTTP client may go without a
	// PICKUP before it's kicked; 0 = the broker default.
	clientInactiveTimeout time.Duration
}

// NewBrokerManager creates a new broker manager
func NewBrokerManager(logger *log.Logger, dataDir string, allowPublic bool, fail2banJail string, fail2banLevel string, neverBan *neverBanList) *BrokerManager {
	bm := &BrokerManager{
		brokers:       make(map[string]*Broker),
		logger:        logger,
		dataDir:       dataDir,
		ctx:           nil, // Will be set when Start() is called
		fail2banJail:  fail2banJail,
		fail2banLevel: fail2banLevel,
		neverBan:      neverBan,
	}

	// Note: Default broker creation is deferred until InitializeDefault() is called with context
	return bm
}

// InitializeDefault creates the default/public broker (called from Start with context)
func (bm *BrokerManager) InitializeDefault(ctx context.Context, allowPublic bool) error {
	bm.mu.Lock()
	defer bm.mu.Unlock()

	bm.ctx = ctx

	// Create default/public broker if allowed
	if allowPublic {
		defaultDataDir := filepath.Join(bm.dataDir, "public")
		if err := os.MkdirAll(defaultDataDir, 0755); err != nil {
			bm.logger.Printf("Warning: Could not create public data dir: %v", err)
		} else {
			db, err := NewDatabase(filepath.Join(defaultDataDir, "moustique.db"))
			if err != nil {
				bm.logger.Printf("Warning: Could not create public database: %v", err)
			} else {
				if err := db.LoadAll(); err != nil {
					bm.logger.Printf("Warning: Could not load public database: %v", err)
				}

				// Create user log file for public broker
				userLogPath := filepath.Join(defaultDataDir, "user.log")
				userLogFile, err := os.OpenFile(userLogPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
				if err != nil {
					bm.logger.Printf("Warning: Could not create public user log file: %v", err)
				}
				userLogger := log.New(userLogFile, "[public] ", log.LstdFlags)

				bm.defaultBroker = NewBroker(bm.logger, db, false, bm.fail2banJail, bm.fail2banLevel, bm.neverBan)
				bm.defaultBroker.SetClientInactiveTimeout(bm.clientInactiveTimeout)
				bm.defaultBroker.SetUserLogger(userLogger, userLogPath)
				bm.defaultBroker.LogUser("Public broker initialized")

				// Publish resubscribe system message for clients to re-register
				bm.defaultBroker.PublishSystemMessage("/server/action/resubscribe", "resubscribe")

				// Start maintenance for public broker
				go bm.defaultBroker.StartMaintenance(ctx)
				bm.logger.Println("Created public/default broker for unauthenticated access")
			}
		}
	}

	return nil
}

// GetOrCreateBroker gets or creates a broker for a specific user
func (bm *BrokerManager) GetOrCreateBroker(username string) (*Broker, error) {
	bm.mu.Lock()
	defer bm.mu.Unlock()

	if broker, exists := bm.brokers[username]; exists {
		return broker, nil
	}

	// Ensure context is set
	if bm.ctx == nil {
		return nil, fmt.Errorf("broker manager context not initialized")
	}

	if username == "" || username == "." || username == ".." || strings.ContainsAny(username, `/\`) {
		return nil, fmt.Errorf("invalid username %q", username)
	}

	// Create user data directory
	userDataDir := filepath.Join(bm.dataDir, "users", username)
	if err := os.MkdirAll(userDataDir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create user data directory: %w", err)
	}

	// Create database for this user
	dbPath := filepath.Join(userDataDir, "moustique.db")
	db, err := NewDatabase(dbPath)
	if err != nil {
		return nil, fmt.Errorf("failed to create database: %w", err)
	}

	// Load existing data
	if err := db.LoadAll(); err != nil {
		bm.logger.Printf("Warning: Could not load database for user %s: %v", username, err)
	}

	// Create user log file
	userLogPath := filepath.Join(userDataDir, "user.log")
	userLogFile, err := os.OpenFile(userLogPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		bm.logger.Printf("Warning: Could not create user log file for %s: %v", username, err)
	}

	userLogger := log.New(userLogFile, fmt.Sprintf("[%s] ", username), log.LstdFlags)

	// Create broker
	broker := NewBroker(bm.logger, db, false, bm.fail2banJail, bm.fail2banLevel, bm.neverBan)
	broker.SetClientInactiveTimeout(bm.clientInactiveTimeout)
	broker.SetUserLogger(userLogger, userLogPath)

	// Set system events broker so this broker can publish system-wide events
	if bm.systemEventsBroker != nil {
		broker.SetSystemEventsBroker(bm.systemEventsBroker, username)
	}

	bm.brokers[username] = broker

	// Publish resubscribe system message for clients to re-register
	broker.PublishSystemMessage("/server/action/resubscribe", "resubscribe")

	// Start maintenance for this user's broker
	go broker.StartMaintenance(bm.ctx)

	bm.logger.Printf("🆕 NEW BROKER: Created broker instance for user: %s", username)
	broker.LogUser("Broker initialized")

	// Publish system event to system events broker (subscription-based)
	if bm.systemEventsBroker != nil {
		message := formatJSON(map[string]interface{}{
			"username":  username,
			"timestamp": time.Now().Unix(),
			"created":   formatNiceDateTime(time.Now().Unix()),
		})
		bm.systemEventsBroker.PublishEvent("/system/event/broker/created", message)
	}

	return broker, nil
}

// GetBroker gets an existing broker (returns nil if not found)
func (bm *BrokerManager) GetBroker(username string) *Broker {
	bm.mu.RLock()
	defer bm.mu.RUnlock()
	return bm.brokers[username]
}

// GetDefaultBroker returns the public/default broker
func (bm *BrokerManager) GetDefaultBroker() *Broker {
	return bm.defaultBroker
}

// SetClientInactiveTimeout sets how long HTTP clients may go without a
// PICKUP before being kicked, for existing and future brokers. 0 keeps the
// broker default.
func (bm *BrokerManager) SetClientInactiveTimeout(d time.Duration) {
	bm.mu.Lock()
	defer bm.mu.Unlock()
	bm.clientInactiveTimeout = d
	for _, b := range bm.brokers {
		b.SetClientInactiveTimeout(d)
	}
	if bm.defaultBroker != nil {
		bm.defaultBroker.SetClientInactiveTimeout(d)
	}
}

// SetSystemEventsBroker sets the broker used for publishing system events
func (bm *BrokerManager) SetSystemEventsBroker(broker *Broker) {
	bm.mu.Lock()
	defer bm.mu.Unlock()
	bm.systemEventsBroker = broker

	// Update all existing brokers to use this system events broker
	for username, b := range bm.brokers {
		b.SetSystemEventsBroker(broker, username)
	}

	// Also update the default broker if it exists
	if bm.defaultBroker != nil {
		bm.defaultBroker.SetSystemEventsBroker(broker, "public")
	}
}

// GetAllUsers returns list of all active users
func (bm *BrokerManager) GetAllUsers() []string {
	bm.mu.RLock()
	defer bm.mu.RUnlock()

	users := make([]string, 0, len(bm.brokers))
	for username := range bm.brokers {
		users = append(users, username)
	}
	return users
}

// SaveAll saves all user databases
func (bm *BrokerManager) SaveAll() error {
	bm.mu.RLock()
	defer bm.mu.RUnlock()

	// Save default broker if exists
	if bm.defaultBroker != nil && bm.defaultBroker.db != nil {
		if err := bm.defaultBroker.db.SaveAll(); err != nil {
			return fmt.Errorf("failed to save public database: %w", err)
		}
	}

	// Save all user brokers
	for username, broker := range bm.brokers {
		if broker.db != nil {
			if err := broker.db.SaveAll(); err != nil {
				return fmt.Errorf("failed to save database for user %s: %w", username, err)
			}
		}
	}

	return nil
}

// UserAuth handles user authentication with persistence
type UserAuth struct {
	users    map[string]*UserData // username -> user data
	mu       sync.RWMutex
	filePath string
}

// UserData for JSON persistence
type UserData struct {
	Username     string `json:"username"`
	PasswordHash string `json:"password_hash"`
	Credits      int64  `json:"credits"` // -1 = unlimited, 0 = none, >0 = count
}

// NewUserAuth creates a new user authentication handler
func NewUserAuth(dataDir string) (*UserAuth, error) {
	// Create users directory
	usersDir := filepath.Join(dataDir, "users")
	if err := os.MkdirAll(usersDir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create users directory: %w", err)
	}

	filePath := filepath.Join(usersDir, "users.json")

	ua := &UserAuth{
		users:    make(map[string]*UserData),
		filePath: filePath,
	}

	// Load existing users
	if err := ua.Load(); err != nil {
		// If file doesn't exist, that's okay
		if !os.IsNotExist(err) {
			return nil, fmt.Errorf("failed to load users: %w", err)
		}
	}

	return ua, nil
}

// Load loads users from disk
func (ua *UserAuth) Load() error {
	ua.mu.Lock()
	defer ua.mu.Unlock()

	data, err := ioutil.ReadFile(ua.filePath)
	if err != nil {
		return err
	}

	var userData []UserData
	if err := json.Unmarshal(data, &userData); err != nil {
		return fmt.Errorf("failed to parse users file: %w", err)
	}

	ua.users = make(map[string]*UserData)
	for i := range userData {
		ua.users[userData[i].Username] = &userData[i]
	}

	return nil
}

// Save saves users to disk
func (ua *UserAuth) Save() error {
	ua.mu.RLock()
	defer ua.mu.RUnlock()

	userData := make([]UserData, 0, len(ua.users))
	for _, user := range ua.users {
		userData = append(userData, *user)
	}

	data, err := json.MarshalIndent(userData, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal users: %w", err)
	}

	if err := ioutil.WriteFile(ua.filePath, data, 0600); err != nil {
		return fmt.Errorf("failed to write users file: %w", err)
	}

	return nil
}

// AddUser adds or updates a user
func (ua *UserAuth) AddUser(username, password string) error {
	ua.mu.Lock()
	if existing, ok := ua.users[username]; ok {
		// Update password but keep credits
		existing.PasswordHash = hashPassword(password)
	} else {
		// New user with 0 credits
		ua.users[username] = &UserData{
			Username:     username,
			PasswordHash: hashPassword(password),
			Credits:      0,
		}
	}
	ua.mu.Unlock()

	return ua.Save()
}

// CreateUser adds a new user and fails if the username is taken, so a public
// SIGNUP can never reset an existing user's password (AddUser would).
func (ua *UserAuth) CreateUser(username, password string) error {
	ua.mu.Lock()
	if _, ok := ua.users[username]; ok {
		ua.mu.Unlock()
		return fmt.Errorf("username already taken")
	}
	ua.users[username] = &UserData{
		Username:     username,
		PasswordHash: hashPassword(password),
		Credits:      0,
	}
	ua.mu.Unlock()

	return ua.Save()
}

// ValidateUser checks if username/password is valid
func (ua *UserAuth) ValidateUser(username, password string) bool {
	ua.mu.RLock()
	defer ua.mu.RUnlock()

	user, exists := ua.users[username]
	if !exists {
		return false
	}
	return user.PasswordHash == hashPassword(password)
}

// GetUserCredits returns the credits for a user (-1 = unlimited, 0 = none, >0 = count)
func (ua *UserAuth) GetUserCredits(username string) int64 {
	ua.mu.RLock()
	defer ua.mu.RUnlock()

	user, exists := ua.users[username]
	if !exists {
		return 0
	}
	return user.Credits
}

// DeductCredit atomically deducts 1 credit from user. Returns true if successful.
func (ua *UserAuth) DeductCredit(username string) bool {
	ua.mu.Lock()
	defer ua.mu.Unlock()

	user, exists := ua.users[username]
	if !exists {
		return false
	}

	// Unlimited credits
	if user.Credits == -1 {
		return true
	}

	// No credits left
	if user.Credits <= 0 {
		return false
	}

	// Deduct credit
	user.Credits--
	ua.Save() // Save after deduction
	return true
}

// AddCredits adds credits to a user
func (ua *UserAuth) AddCredits(username string, amount int64) error {
	ua.mu.Lock()
	defer ua.mu.Unlock()

	user, exists := ua.users[username]
	if !exists {
		return fmt.Errorf("user not found: %s", username)
	}

	// Don't modify if already unlimited
	if user.Credits == -1 {
		return nil
	}

	user.Credits += amount
	return ua.Save()
}

// SetCredits sets the exact credit amount for a user (-1 = unlimited)
func (ua *UserAuth) SetCredits(username string, amount int64) error {
	ua.mu.Lock()
	defer ua.mu.Unlock()

	user, exists := ua.users[username]
	if !exists {
		return fmt.Errorf("user not found: %s", username)
	}

	user.Credits = amount
	return ua.Save()
}

// superadminUsername is the reserved username that is allowed to access the
// ADMIN/* endpoints (the /superadmin panel). It must exist as a regular user
// (see UserAuth) with its own password - there is no separate admin password.
const superadminUsername = "superadmin"

// extractBasicAuth parses the "Authorization: Basic ..." header from an HTTP
// request and returns the decoded username/password. ok is false if the
// header is missing or malformed.
func extractBasicAuth(req *http.Request) (username, password string, ok bool) {
	authHeader := req.Header.Get("Authorization")
	const prefix = "Basic "
	if authHeader == "" || !strings.HasPrefix(authHeader, prefix) {
		return "", "", false
	}

	decoded, err := base64.StdEncoding.DecodeString(authHeader[len(prefix):])
	if err != nil {
		return "", "", false
	}

	credentials := strings.SplitN(string(decoded), ":", 2)
	if len(credentials) != 2 {
		return "", "", false
	}

	return credentials[0], credentials[1], true
}

// hashPassword creates a SHA256 hash of the password
func hashPassword(password string) string {
	hash := sha256.Sum256([]byte(password))
	return hex.EncodeToString(hash[:])
}

// Server handles HTTP connections
type Server struct {
	port                 int
	timeout              time.Duration
	logger               *log.Logger
	accessLogger         *RotatingLogger
	errorLogger          *RotatingLogger
	brokerManager        *BrokerManager
	userAuth             *UserAuth
	security             *SecurityChecker
	rateLimiter          *RateLimiter
	ipStats              *IPStats
	lightning            *LightningRuntime
	lightningDB          *LightningDB
	lightningCfg         *LightningConfig
	systemEventsCfg      *SystemEventsConfig
	systemEventsBroker   *Broker
	systemEventsBrokerMu sync.RWMutex // guards systemEventsBroker for cross-goroutine readers (e.g. landing server)
	debug                bool
	version              string
	allowPublic          bool
	maxRequestSize       int64
	maxTopicLength       int
	maxMessageSize       int64
	neverBan             *neverBanList
	// longPollMaxWait caps PICKUP's wait parameter; 0 = long-poll off (wait ignored).
	longPollMaxWait time.Duration
	ctx             context.Context
}

// NewServer creates a new HTTP server
func NewServer(port int, timeout time.Duration, logger *log.Logger, dataDir string, debug bool, Version string, allowPublic bool, allowedPeers []string, maxRequestSize int64, maxTopicLength int, maxMessageSize int64, defaultRateLimit int, fail2banJail string, fail2banLevel string, logDir string, lightningCfg *LightningConfig, systemEventsCfg *SystemEventsConfig, neverBan *neverBanList) (*Server, error) {
	// Create data directory
	if err := os.MkdirAll(dataDir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create data directory: %w", err)
	}

	userAuth, err := NewUserAuth(dataDir)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize user auth: %w", err)
	}

	// Create access logger
	accessLogger, err := NewRotatingLogger(logDir, "moustique_access.log")
	if err != nil {
		logger.Printf("Warning: Failed to create access logger: %v", err)
		accessLogger = nil // Continue without access logging
	}

	// Create error logger
	errorLogger, errLog := NewRotatingLogger(logDir, "moustique_error.log")
	if errLog != nil {
		logger.Printf("Warning: Failed to create error logger: %v", errLog)
		errorLogger = nil // Continue without error logging
	}

	// Initialize Lightning if enabled
	var lightningRuntime *LightningRuntime
	var lightningDB *LightningDB

	if lightningCfg != nil && lightningCfg.Enabled {
		// Create Lightning database
		ldb, err := NewLightningDB(dataDir)
		if err != nil {
			logger.Printf("Warning: Failed to initialize Lightning DB: %v", err)
		} else {
			lightningDB = ldb

			// Get API credentials from environment
			apiKey := ""
			webhookSecret := ""
			if lightningCfg.APIKeyEnv != "" {
				apiKey = os.Getenv(lightningCfg.APIKeyEnv)
			}
			if lightningCfg.WebhookSecretEnv != "" {
				webhookSecret = os.Getenv(lightningCfg.WebhookSecretEnv)
			}

			if apiKey == "" {
				logger.Println("Lightning enabled but API key not found in environment - Lightning features disabled")
			} else {
				lightningRuntime = &LightningRuntime{
					Enabled:       true,
					Provider:      lightningCfg.Provider,
					APIKey:        apiKey,
					WebhookSecret: webhookSecret,
					LNBitsURL:     lightningCfg.LNBitsURL,
				}

				// Initialize the appropriate client based on provider
				if lightningCfg.Provider == "lnbits" {
					if lightningCfg.LNBitsURL == "" {
						logger.Println("Lightning provider is 'lnbits' but lnbits_url not configured - Lightning features disabled")
						lightningRuntime = nil
					} else {
						lightningRuntime.LNBitsClient = NewLNBitsClient(apiKey, lightningCfg.LNBitsURL)
						logger.Printf("Lightning Network payments enabled via LNBits at %s", lightningCfg.LNBitsURL)
					}
				} else if lightningCfg.Provider == "opennode" {
					lightningRuntime.OpenNodeClient = NewOpenNodeClient(apiKey)
					logger.Println("Lightning Network payments enabled via OpenNode")
				} else {
					logger.Printf("Unknown Lightning provider '%s' - Lightning features disabled", lightningCfg.Provider)
					lightningRuntime = nil
				}
			}
		}
	}

	return &Server{
		port:               port,
		timeout:            timeout,
		logger:             logger,
		accessLogger:       accessLogger,
		errorLogger:        errorLogger,
		brokerManager:      NewBrokerManager(logger, dataDir, allowPublic, fail2banJail, fail2banLevel, neverBan),
		userAuth:           userAuth,
		security:           NewSecurityChecker(allowedPeers),
		rateLimiter:        NewRateLimiter(defaultRateLimit, dataDir),
		ipStats:            NewIPStats(logger, nil),
		lightning:          lightningRuntime,
		lightningDB:        lightningDB,
		lightningCfg:       lightningCfg,
		systemEventsCfg:    systemEventsCfg,
		systemEventsBroker: nil, // Initialized in Start() after brokers are ready
		debug:              debug,
		version:            Version,
		allowPublic:        allowPublic,
		maxRequestSize:     maxRequestSize,
		maxTopicLength:     maxTopicLength,
		maxMessageSize:     maxMessageSize,
		neverBan:           neverBan,
	}, nil
}

// AddUser adds a user to the system
func (s *Server) AddUser(username, password string) error {
	if err := s.userAuth.AddUser(username, password); err != nil {
		return err
	}
	s.logger.Printf("User added: %s", username)
	return nil
}

// StartMQTT starts the MQTT server on the specified port
func (s *Server) StartMQTT(port int) error {
	if port == 0 {
		s.logger.Println("MQTT disabled (port not configured)")
		return nil
	}

	mqttServer := NewMQTTServer(s.brokerManager, s.userAuth, s.logger)
	if err := mqttServer.Start(port); err != nil {
		return fmt.Errorf("failed to start MQTT server: %w", err)
	}

	s.logger.Printf("MQTT server started on port %d", port)
	return nil
}

// initSystemEventsBroker initializes the system events broker if configured
func (s *Server) initSystemEventsBroker() error {
	if s.systemEventsCfg == nil || !s.systemEventsCfg.Enabled {
		s.logger.Println("System events broker disabled")
		return nil
	}

	if s.systemEventsCfg.Username == "" || s.systemEventsCfg.Password == "" {
		return fmt.Errorf("system_events enabled but username/password not configured")
	}

	// Ensure the user exists (create if not)
	if !s.userAuth.ValidateUser(s.systemEventsCfg.Username, s.systemEventsCfg.Password) {
		// User doesn't exist or password is wrong - create/update
		if err := s.userAuth.AddUser(s.systemEventsCfg.Username, s.systemEventsCfg.Password); err != nil {
			return fmt.Errorf("failed to create system events user: %w", err)
		}
		s.logger.Printf("Created system events user: %s", s.systemEventsCfg.Username)
	}

	// Get or create the broker for this user
	broker, err := s.brokerManager.GetOrCreateBroker(s.systemEventsCfg.Username)
	if err != nil {
		return fmt.Errorf("failed to get system events broker: %w", err)
	}

	s.systemEventsBrokerMu.Lock()
	s.systemEventsBroker = broker
	s.systemEventsBrokerMu.Unlock()

	// Set the system broker on IPStats so it can publish events
	s.ipStats.SetSystemBroker(broker)

	// Set the system broker on BrokerManager so it can publish broker creation events
	s.brokerManager.SetSystemEventsBroker(broker)

	s.logger.Printf("System events broker initialized for user: %s", s.systemEventsCfg.Username)
	return nil
}

// GetSystemEventsBroker returns the system events broker in a thread-safe way.
// It may return nil if system events are disabled or not yet initialized
// (e.g. called from another goroutine, such as the landing server, before
// Start() has finished running initSystemEventsBroker()).
func (s *Server) GetSystemEventsBroker() *Broker {
	s.systemEventsBrokerMu.RLock()
	defer s.systemEventsBrokerMu.RUnlock()
	return s.systemEventsBroker
}

// Start starts the HTTP server
func (s *Server) Start(ctx context.Context) error {
	s.ctx = ctx
	// Initialize broker manager with context and create default broker if needed
	if err := s.brokerManager.InitializeDefault(ctx, s.allowPublic); err != nil {
		return fmt.Errorf("failed to initialize broker manager: %w", err)
	}

	// Initialize system events broker if configured
	if err := s.initSystemEventsBroker(); err != nil {
		return fmt.Errorf("failed to initialize system events broker: %w", err)
	}

	listener, err := net.Listen("tcp", fmt.Sprintf(":%d", s.port))
	if err != nil {
		return fmt.Errorf("failed to listen: %w", err)
	}
	defer listener.Close()

	s.logger.Printf("Starting Moustique Multi-Tenant Server on port %d", s.port)
	if s.allowPublic {
		s.logger.Printf("Public/unauthenticated access is ENABLED")
	}

	// Start rate limiter cleanup goroutine
	go func() {
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.rateLimiter.Cleanup()
			}
		}
	}()

	maxConnections := 1000
	semaphore := make(chan struct{}, maxConnections)

	// Accept connections
	for {
		select {
		case <-ctx.Done():
			return nil
		default:
		}

		conn, err := listener.Accept()
		if err != nil {
			select {
			case <-ctx.Done():
				return nil
			default:
				s.logger.Printf("Accept error: %v", err)
				if strings.Contains(err.Error(), "too many open files") {
					time.Sleep(100 * time.Millisecond)
				}
				continue
			}
		}

		// Wait for slot in semaphore
		select {
		case semaphore <- struct{}{}:
			go func(c net.Conn) {
				defer func() {
					<-semaphore
					if r := recover(); r != nil {
						s.logger.Printf("Panic in connection handler: %v", r)
					}
				}()
				s.handleConnection(c)
			}(conn)
		case <-ctx.Done():
			conn.Close()
			return nil
		default:
			if s.debug {
				s.logger.Printf("Connection limit reached, rejecting connection")
			}
			conn.Write([]byte("HTTP/1.1 503 Service Unavailable\r\n\r\n"))
			conn.Close()
		}
	}
}

func (s *Server) handleConnection(conn net.Conn) {
	defer func() {
		conn.Close()
		if r := recover(); r != nil {
			s.logger.Printf("Recovered from panic in handleConnection: %v", r)
		}
	}()

	if err := conn.SetDeadline(time.Now().Add(s.timeout)); err != nil {
		if s.debug {
			s.logger.Printf("Failed to set deadline: %v", err)
		}
		return
	}

	// Get connection IP (for peer authorization)
	remoteAddr := conn.RemoteAddr().String()
	connHost, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		if s.debug {
			s.logger.Printf("Failed to parse remote address: %v", err)
		}
		return
	}

	if !s.security.IsPeerAllowed(connHost) {
		s.sendUnauthorized(conn, "Peer not allowed")
		if s.debug {
			s.logger.Printf("Unauthorized request from %s", connHost)
		}
		return
	}

	// Read request
	req, err := s.readRequest(conn)
	if err != nil {
		if s.debug {
			s.logger.Printf("Failed to read request: %v", err)
		}
		s.sendBadRequest(conn)
		return
	}

	// Determine client IP (check proxy headers if connection is from localhost)
	clientIP := s.getClientIP(req, connHost)

	// Handle request
	s.handleRequest(conn, req, clientIP)
}

// getClientIP extracts the real client IP from proxy headers if the connection
// is from a trusted proxy (localhost), otherwise returns the connection IP.
func (s *Server) getClientIP(req *http.Request, connHost string) string {
	// Only trust proxy headers from localhost (nginx)
	if connHost == "127.0.0.1" || connHost == "::1" || connHost == "localhost" {
		// Check X-Real-IP first (preferred, set by nginx)
		if xri := req.Header.Get("X-Real-IP"); xri != "" {
			// Validate it looks like an IP
			if ip := net.ParseIP(xri); ip != nil {
				return xri
			}
		}

		// Check X-Forwarded-For (may contain multiple IPs, use first)
		if xff := req.Header.Get("X-Forwarded-For"); xff != "" {
			// X-Forwarded-For can be "client, proxy1, proxy2" - take the first
			if comma := strings.Index(xff, ","); comma > 0 {
				xff = strings.TrimSpace(xff[:comma])
			}
			if ip := net.ParseIP(xff); ip != nil {
				return xff
			}
		}
	}

	return connHost
}

func (s *Server) readRequest(conn net.Conn) (*http.Request, error) {
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	reader := bufio.NewReader(conn)
	req, err := http.ReadRequest(reader)
	if err != nil {
		return nil, err
	}
	return req, nil
}

func (s *Server) handleRequest(conn net.Conn, req *http.Request, peerHost string) {
	start := time.Now()
	statusCode := 200 // default to 200 OK
	var username string

	// Handle CORS preflight requests
	if req.Method == "OPTIONS" {
		s.sendCORSPreflight(conn)
		return
	}

	// Record IP statistics
	s.ipStats.RecordRequest(peerHost)

	// Defer access logging
	defer func() {
		duration := float64(time.Since(start).Nanoseconds()) / 1e6 // milliseconds

		// Log to access logger if available
		if s.accessLogger != nil {
			s.accessLogger.LogAccess(peerHost, req.Method, req.URL.Path, username, statusCode, duration)
		} else {
			// Fallback to main logger if access logger is not available
			s.logger.Printf("ACCESS %s %s %s user=%s status=%d duration=%.2fms",
				peerHost, req.Method, req.URL.Path, username, statusCode, duration)
		}
	}()

	// Parse form data
	var rawParams url.Values
	if req.Method == "GET" {
		rawParams = req.URL.Query()
	} else {
		// Limit request body size
		limitedReader := io.LimitReader(req.Body, s.maxRequestSize)
		body, err := ioutil.ReadAll(limitedReader)
		req.Body.Close()
		if err != nil {
			s.sendBadRequest(conn)
			return
		}

		// Check if body was truncated (exceeded limit)
		if int64(len(body)) == s.maxRequestSize {
			if s.debug {
				s.logger.Printf("Request body too large from %s", peerHost)
			}
			// Record oversized request
			defaultBroker := s.brokerManager.GetDefaultBroker()
			if defaultBroker != nil {
				defaultBroker.RecordInvalidRequest(peerHost, "oversized_request")
			}
			// Log error
			if s.errorLogger != nil {
				s.errorLogger.LogError(peerHost, "oversized_request", fmt.Sprintf("Request exceeded max size of %d bytes", s.maxRequestSize))
			}
			s.sendErrorWithStatus(conn, 413, "Request Entity Too Large")
			return
		}

		rawParams, err = url.ParseQuery(string(body))
		if err != nil {
			if s.debug {
				s.logger.Printf("Failed to parse query: %v", err)
			}
			s.sendBadRequest(conn)
			return
		}
	}

	// Decode all parameters (ROT13+Base64)
	params := decodeParams(rawParams)

	// Route to handler
	path := strings.Trim(req.URL.Path, "/")

	// Public endpoints (no auth required)
	switch path {
	case "":
		s.ServeWebAdmin(conn)
		return
	case "admin":
		s.ServeWebAdmin(conn)
		return
	case "VERSION":
		s.handleVersion(conn, "running")
		return
	case "FILEVERSION":
		s.handleVersion(conn, "file")
		return
	case "superadmin":
		s.ServeSuperAdmin(conn)
		return
	case "signup":
		s.ServeSignup(conn)
		return
	case "SIGNUP":
		s.handleSignup(conn, params)
		return
	case "favicon.ico", "favicon.svg":
		s.ServeFavicon(conn)
		return
	case "moustique_logo.png":
		s.ServeLogo(conn)
		return
	case "robots.txt":
		s.ServeRobotsTxt(conn)
		return
	case "moustique.js":
		s.ServeMoustiqueJS(conn)
		return
	}

	// Webhook endpoint for Lightning payment notifications (no auth required)
	if strings.HasPrefix(path, "webhook/") {
		if path == "webhook/lnbits" && req.Method == "POST" {
			s.handleLNBitsWebhook(conn, req)
			return
		}
		s.sendNotFound(conn)
		return
	}

	// API endpoints (HTTP REST API with Basic Auth)
	if strings.HasPrefix(path, "api/") {
		apiUsername, apiPassword, ok := extractBasicAuth(req)
		if !ok {
			s.sendUnauthorized(conn, "Authorization header required")
			return
		}

		// Validate user
		if !s.userAuth.ValidateUser(apiUsername, apiPassword) {
			s.sendUnauthorized(conn, "Invalid credentials")
			return
		}

		// Parse query parameters for package/charge_id
		queryParams := make(map[string]string)
		for key, values := range req.URL.Query() {
			if len(values) > 0 {
				queryParams[key] = values[0]
			}
		}

		// Route to API handler
		switch path {
		case "api/credits":
			s.handleGetCredits(conn, queryParams, apiUsername)
		case "api/packages":
			s.handleGetPackages(conn, queryParams, apiUsername)
		case "api/buy_credits":
			s.handleBuyCredits(conn, queryParams, apiUsername)
		case "api/check_invoice":
			s.handleCheckInvoice(conn, queryParams, apiUsername)
		default:
			s.sendNotFound(conn)
		}
		return
	}

	// Admin endpoints (require login as the reserved "superadmin" user, via Basic Auth)
	if strings.HasPrefix(path, "ADMIN/") {
		adminUsername, adminPassword, ok := extractBasicAuth(req)
		if !ok {
			s.sendUnauthorized(conn, "Authorization header required")
			return
		}
		if !s.validateSuperAdmin(adminUsername, adminPassword) {
			s.sendUnauthorized(conn, "Invalid credentials")
			return
		}

		switch path {
		case "ADMIN/LIST_USERS":
			s.handleAdminListUsers(conn, params)
		case "ADMIN/ADD_USER":
			s.handleAdminAddUser(conn, params)
		case "ADMIN/DELETE_USER":
			s.handleAdminDeleteUser(conn, params)
		case "ADMIN/SET_RATE_LIMIT":
			s.handleAdminSetRateLimit(conn, params)
		case "ADMIN/GET_RATE_LIMIT":
			s.handleAdminGetRateLimit(conn, params)
		case "ADMIN/SERVER_LOG":
			s.GetRecentLogs(conn, 100)
		case "ADMIN/ALL_CLIENTS":
			s.handleAdminAllClients(conn, params)
		case "ADMIN/ALL_IPS":
			s.handleAdminAllIPs(conn, params)
		case "ADMIN/ALL_CROOKS":
			s.handleAdminAllCrooks(conn, params)
		default:
			s.sendNotFound(conn)
		}
		return
	}

	// Determine which broker to use
	var broker *Broker
	var err error

	username = params["username"] // Set in outer scope for access logging
	password := params["password"]

	if username == "" || password == "" {
		// No credentials provided - use default broker if allowed
		if !s.allowPublic {
			s.sendUnauthorized(conn, "Username and password required")
			return
		}
		broker = s.brokerManager.GetDefaultBroker()
		if broker == nil {
			s.sendError(conn, fmt.Errorf("public access not configured"))
			return
		}
		if s.debug {
			s.logger.Printf("Using public broker for unauthenticated request from %s:%s", peerHost, params["from"])
		}
	} else {
		// Credentials provided - validate and get user broker
		if !s.userAuth.ValidateUser(username, password) {
			// Record invalid credentials attempt
			defaultBroker := s.brokerManager.GetDefaultBroker()
			if defaultBroker != nil {
				defaultBroker.RecordInvalidRequest(peerHost, "invalid_credentials")
			}
			// Log error
			if s.errorLogger != nil {
				s.errorLogger.LogError(peerHost, "invalid_credentials", fmt.Sprintf("Failed login attempt for user: %s", username))
			}
			s.sendUnauthorized(conn, "Invalid credentials")
			return
		}

		// Proven to hold real credentials — exempt from banning regardless
		// of what happens later in this or any future request from this
		// IP (see neverban.go's MarkAuthenticated doc comment). Marked
		// before the rate-limit check on purpose: knowing the password is
		// the trust signal, independent of whether this particular request
		// happens to exceed the rate limit.
		s.neverBan.MarkAuthenticated(peerHost)

		// Check rate limit for authenticated users
		if !s.rateLimiter.AllowRequest(username) {
			limit := s.rateLimiter.GetUserLimit(username)
			if s.debug {
				s.logger.Printf("Rate limit exceeded for user %s (limit: %d req/min)", username, limit)
			}
			// Get or create broker to record rate limit violation
			broker, _ := s.brokerManager.GetOrCreateBroker(username)
			if broker != nil {
				broker.RecordInvalidRequest(peerHost, "rate_limit_exceeded")
			}
			// Log error
			if s.errorLogger != nil {
				s.errorLogger.LogError(peerHost, "rate_limit_exceeded", fmt.Sprintf("User %s exceeded rate limit of %d req/min", username, limit))
			}
			s.sendErrorWithStatus(conn, 429, "Too Many Requests")
			return
		}

		broker, err = s.brokerManager.GetOrCreateBroker(username)
		if err != nil {
			s.sendError(conn, fmt.Errorf("failed to get broker: %w", err))
			return
		}
	}

	// Update request count
	broker.mu.Lock()
	broker.requestCount++
	if broker.minuteRequestCountTimestamp == 0 || time.Now().Unix()-broker.minuteRequestCountTimestamp > 60 {
		broker.minuteRequestCountTimestamp = time.Now().Unix()
		broker.minuteRequestCount = 0
	}
	broker.minuteRequestCount++
	broker.mu.Unlock()

	var waited time.Duration // long-poll wait, kept out of serve time

	// Route to specific handler
	switch path {
	case "PICKUP":
		waited = s.handlePickup(conn, params, peerHost, broker)
	case "POST":
		s.handlePost(conn, params, peerHost, broker)
	case "SUBSCRIBE":
		s.handleSubscribe(conn, params, peerHost, broker)
	case "PUTVAL":
		s.handlePutVal(conn, params, peerHost, broker)
	case "GETVAL":
		s.handleGetVal(conn, params, broker)
	case "GETVALSBYREGEX":
		s.handleGetValsByRegex(conn, params, broker)
	case "DELETE":
		s.handleDeleteVal(conn, params, broker)
	case "TOPICDETAIL":
		s.handleTopicDetail(conn, params, broker)
	case "STATUS":
		s.handleStatus(conn, params, broker)
	case "STATS":
		s.handleStats(conn, params, broker)
	case "CLIENTS":
		s.handleClients(conn, params, broker)
	case "POSTERS":
		s.handlePosters(conn, params, broker)
	case "LOG":
		s.handleLog(conn, params, broker)
	case "TOPICS":
		s.handleTopics(conn, params, broker)
	case "CROOKS":
		s.handleCrooks(conn, params, broker)
	case "CLIENT_DETAIL":
		s.handleClientDetail(conn, params, broker)
	case "PROVIDER_DETAIL":
		s.handleProviderDetail(conn, params, broker)
	case "SET_ABOUT_ME":
		s.handleSetAboutMe(conn, params, broker)
	case "BUY_CREDITS":
		s.handleBuyCredits(conn, params, username)
	case "CHECK_INVOICE":
		s.handleCheckInvoice(conn, params, username)
	case "CREDITS":
		s.handleGetCredits(conn, params, username)
	default:
		// Whitelist legitimate browser resources that should just get 404, not banned
		legitimateResources := []string{".css", ".js", ".png", ".jpg", ".jpeg", ".gif", ".svg", ".ico", ".woff", ".woff2", ".ttf", ".eot"}
		isLegitResource := false
		for _, ext := range legitimateResources {
			if strings.HasSuffix(path, ext) {
				isLegitResource = true
				break
			}
		}

		// Ban everything else - scanning attempts, invalid endpoints, etc
		if !isLegitResource {
			if s.debug {
				s.logger.Printf("Invalid endpoint '%s' from %s - recording as crook", path, peerHost)
			}
			broker.RecordInvalidRequest(peerHost, "invalid_endpoint")
			// Log error
			if s.errorLogger != nil {
				s.errorLogger.LogError(peerHost, "invalid_endpoint", fmt.Sprintf("Invalid endpoint: %s", path))
			}
		}
		s.sendNotFound(conn)
	}

	// Track serve time for broker stats
	elapsed := float64((time.Since(start) - waited).Nanoseconds()) / 1e6
	broker.mu.Lock()
	broker.serveTime += elapsed
	broker.mu.Unlock()
}

// Handler methods

func (s *Server) handlePickup(conn net.Conn, params map[string]string, peerHost string, broker *Broker) time.Duration {
	client := params["client"]
	if client == "" {
		if s.debug {
			s.logger.Printf("PICKUP request missing client parameter")
		}
		s.sendNotFound(conn)
		return 0
	}

	if s.longPollMaxWait > 0 && params["wait"] != "" && params["wait"] != "0" {
		return s.handleLongPollPickup(conn, params["wait"], client, peerHost, broker)
	}

	messages, err := broker.Pickup(client, peerHost)
	if err != nil {
		s.sendError(conn, err)
		return 0
	}

	s.sendJSON(conn, messages)
	return 0
}

// handleLongPollPickup serves PICKUP with wait=<seconds>. See longpoll.go.
func (s *Server) handleLongPollPickup(conn net.Conn, waitParam, client, peerHost string, broker *Broker) time.Duration {
	secs, err := strconv.ParseUint(waitParam, 10, 32)
	if err != nil {
		s.sendBadRequest(conn)
		return 0
	}
	wait := s.longPollMaxWait
	if maxSecs := uint64(s.longPollMaxWait / time.Second); secs < maxSecs {
		wait = time.Duration(secs) * time.Second
	}

	// handleConnection's deadline (server.timeout) is far shorter than the wait.
	if err := conn.SetDeadline(time.Now().Add(wait + longPollWriteMargin)); err != nil {
		return 0
	}

	// The request has been read and responses are Connection: close, so the
	// client sends nothing more: a read returning means it hung up.
	done := make(chan struct{})
	go func() {
		var b [1]byte
		if _, err := conn.Read(b[:]); err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				return
			}
			close(done)
		}
	}()

	ctx := s.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	messages, waited := broker.PickupWait(ctx, done, client, peerHost, wait)
	if err := s.writeJSON(conn, messages); err != nil {
		if n := countMessages(messages); n > 0 {
			broker.RecordLongPollWriteError(client, n)
		}
	}
	return waited
}

// longPollWriteMargin is the time left to write the answer after a full wait.
const longPollWriteMargin = 5 * time.Second

// validateInput validates topic and message inputs
func (s *Server) validateInput(topic, message string) error {
	// Validate topic length
	if len(topic) > s.maxTopicLength {
		return fmt.Errorf("topic name %s too long (max %d characters)", topic, s.maxTopicLength)
	}

	// Validate topic characters (alphanumeric, underscore, hyphen, dot, slash)
	for _, c := range topic {
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') || c == '_' || c == '-' || c == '.' || c == '/' || c == ' ' || c == ':' || c == 'è' || c == 'é' || c == '[' || c == ']') {
			return fmt.Errorf("topic %s contains invalid characters", topic)
		}
	}

	// Validate message size
	if int64(len(message)) > s.maxMessageSize {
		return fmt.Errorf("message on topic %s too large (max %d bytes)", topic, s.maxMessageSize)
	}

	return nil
}

// validateSubscribeTopic validates topic for SUBSCRIBE (allows wildcards)
func (s *Server) validateSubscribeTopic(topic string) error {
	// Validate topic length
	if len(topic) > s.maxTopicLength {
		return fmt.Errorf("topic name %s too long (max %d characters)", topic, s.maxTopicLength)
	}

	// Validate topic characters (allow +, *, and # for wildcards)
	for _, c := range topic {
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') || c == '_' || c == '-' || c == '.' || c == '/' || c == '+' || c == '*' || c == '#' || c == ' ' || c == ':' || c == 'è' || c == 'é' || c == '[' || c == ']') {
			return fmt.Errorf("topic %s contains invalid characters", topic)
		}
	}

	return nil
}

func (s *Server) handlePost(conn net.Conn, params map[string]string, peerHost string, broker *Broker) {
	topic := params["topic"]
	message := params["message"]
	from := params["from"]

	if topic == "" || message == "" {
		s.sendNotFound(conn)
		return
	}

	// Validate inputs
	if err := s.validateInput(topic, message); err != nil {
		if s.debug {
			s.logger.Printf("Validation error from %s: %v", peerHost, err)
		}
		broker.RecordInvalidRequest(peerHost, "validation_error")
		// Log error
		if s.errorLogger != nil {
			s.errorLogger.LogError(peerHost, "validation_error", fmt.Sprintf("POST validation failed: %v", err))
		}
		s.sendBadRequest(conn)
		return
	}

	updatedTime := time.Now().Unix()
	if t := params["updated_time"]; t != "" {
		if parsed, err := strconv.ParseInt(t, 10, 64); err == nil {
			updatedTime = parsed
		}
	}

	err := broker.Publish(topic, message, from, peerHost, updatedTime)
	if err != nil {
		s.sendError(conn, err)
		return
	}

	s.sendOK(conn)
}

func (s *Server) handleSubscribe(conn net.Conn, params map[string]string, peerHost string, broker *Broker) {
	topic := params["topic"]
	client := params["client"]

	if topic == "" || client == "" {
		s.sendNotFound(conn)
		return
	}

	// Validate topic for subscribe (allow wildcards + and *)
	if err := s.validateSubscribeTopic(topic); err != nil {
		if s.debug {
			s.logger.Printf("Validation error from %s: %v", peerHost, err)
		}
		broker.RecordInvalidRequest(peerHost, "validation_error")
		// Log error
		if s.errorLogger != nil {
			s.errorLogger.LogError(peerHost, "validation_error", fmt.Sprintf("SUBSCRIBE validation failed: %v", err))
		}
		s.sendBadRequest(conn)
		return
	}

	err := broker.Subscribe(topic, client, peerHost)
	if err != nil {
		s.sendError(conn, err)
		return
	}

	s.sendOK(conn)
}

func (s *Server) handlePutVal(conn net.Conn, params map[string]string, peerHost string, broker *Broker) {
	valname := params["valname"]
	val := params["val"]
	message := params["message"]
	from := params["from"]

	if valname == "" || (val == "" && message == "") {
		s.sendNotFound(conn)
		return
	}

	// Validate valname as topic and message
	if err := s.validateInput(valname, message); err != nil {
		if s.debug {
			s.logger.Printf("Validation error: %v", err)
		}
		broker.RecordInvalidRequest(peerHost, "validation_error")
		// Log error
		if s.errorLogger != nil {
			s.errorLogger.LogError(peerHost, "validation_error", fmt.Sprintf("PUT validation failed: %v", err))
		}
		s.sendBadRequest(conn)
		return
	}

	updatedTime := time.Now().Unix()
	if t := params["updated_time"]; t != "" {
		if parsed, err := strconv.ParseInt(t, 10, 64); err == nil {
			updatedTime = parsed
		}
	}

	err := broker.PutValue(valname, val, message, from, updatedTime)
	if err != nil {
		s.sendError(conn, err)
		return
	}

	s.sendOK(conn)
}

func (s *Server) handleGetVal(conn net.Conn, params map[string]string, broker *Broker) {
	topic := params["topic"]
	if topic == "" {
		s.sendNotFound(conn)
		return
	}

	value, err := broker.GetValue(topic)
	if err != nil {
		s.sendNotFound(conn)
		return
	}

	s.sendJSON(conn, value)
}

func (s *Server) handleGetValsByRegex(conn net.Conn, params map[string]string, broker *Broker) {
	pattern := params["topic"]
	if pattern == "" {
		s.sendNotFound(conn)
		return
	}

	values, err := broker.GetValuesByRegex(pattern)
	if err != nil {
		s.sendError(conn, err)
		return
	}

	s.sendJSON(conn, values)
}

func (s *Server) handleTopicDetail(conn net.Conn, params map[string]string, broker *Broker) {
	topic := params["topic"]
	if topic == "" {
		s.sendNotFound(conn)
		return
	}
	s.sendJSON(conn, broker.GetTopicDetail(topic))
}

func (s *Server) handleDeleteVal(conn net.Conn, params map[string]string, broker *Broker) {
	topic := params["topic"]
	if topic == "" {
		s.sendNotFound(conn)
		return
	}

	count, err := broker.DeleteValue(topic)
	if err != nil {
		s.sendError(conn, err)
		return
	}

	s.sendJSON(conn, map[string]int{"deleted": count})
}

func (s *Server) handleVersion(conn net.Conn, versionType string) {
	switch versionType {
	case "running":
		s.sendJSON(conn, s.version)
	case "file":
		fileversion, err := GetFileVersion()
		if err != nil {
			s.sendNotFound(conn)
			return
		}
		s.sendJSON(conn, fileversion)
	}
}

func (s *Server) handleSignup(conn net.Conn, params map[string]string) {
	// Get username and password from params (already ROT13+Base64 encoded)
	username := params["username"]
	password := params["password"]

	if username == "" || password == "" {
		s.sendError(conn, fmt.Errorf("username and password required"))
		return
	}

	// decodeParams has already undone the ROT13+Base64 encoding.
	decodedUsername := username
	decodedPassword := password

	// Validate username
	if len(decodedUsername) < 3 || len(decodedUsername) > 32 {
		s.sendError(conn, fmt.Errorf("username must be 3-32 characters"))
		return
	}

	// Validate password
	if len(decodedPassword) < 8 {
		s.sendError(conn, fmt.Errorf("password must be at least 8 characters"))
		return
	}

	if strings.ContainsAny(decodedUsername, `/\`) || strings.Contains(decodedUsername, "..") {
		s.sendError(conn, fmt.Errorf("username contains invalid characters"))
		return
	}

	if err := s.userAuth.CreateUser(decodedUsername, decodedPassword); err != nil {
		s.sendError(conn, fmt.Errorf("failed to create user: %v", err))
		return
	}

	s.logger.Printf("New user registered: %s", decodedUsername)

	// Send success response
	s.sendJSON(conn, map[string]string{
		"status":  "success",
		"message": "Account created successfully",
	})
}

func (s *Server) handleStatus(conn net.Conn, params map[string]string, broker *Broker) {
	html := s.buildStatusPage(broker)
	s.sendHTML(conn, html)
}

func (s *Server) handleStats(conn net.Conn, params map[string]string, broker *Broker) {
	stats := broker.GetStats()
	s.sendJSON(conn, stats)
}

func (s *Server) handleClients(conn net.Conn, params map[string]string, broker *Broker) {
	clients := broker.GetClients()
	s.sendJSON(conn, clients)
}

func (s *Server) handlePosters(conn net.Conn, params map[string]string, broker *Broker) {
	posters := broker.GetPosters()
	s.sendJSON(conn, posters)
}

func (s *Server) handleTopics(conn net.Conn, params map[string]string, broker *Broker) {
	topics := broker.GetTopics()
	s.sendJSON(conn, topics)
}

func (s *Server) handleCrooks(conn net.Conn, params map[string]string, broker *Broker) {
	crooks := broker.GetCrooks()
	s.sendJSON(conn, crooks)
}

func (s *Server) handleClientDetail(conn net.Conn, params map[string]string, broker *Broker) {
	clientName := params["client"]
	if clientName == "" {
		s.sendBadRequest(conn)
		return
	}

	detail := broker.GetClientDetail(clientName)
	if detail == nil {
		s.sendNotFound(conn)
		return
	}

	s.sendJSON(conn, detail)
}

func (s *Server) handleProviderDetail(conn net.Conn, params map[string]string, broker *Broker) {
	providerName := params["provider"]
	if providerName == "" {
		s.sendBadRequest(conn)
		return
	}

	detail := broker.GetProviderDetail(providerName)
	if detail == nil {
		s.sendNotFound(conn)
		return
	}

	s.sendJSON(conn, detail)
}

func (s *Server) handleSetAboutMe(conn net.Conn, params map[string]string, broker *Broker) {
	clientName := params["client"]
	providerName := params["provider"]
	aboutMe := params["about_me"]

	if aboutMe == "" {
		s.sendBadRequest(conn)
		return
	}

	// Set for client if specified
	if clientName != "" {
		if err := broker.SetClientAboutMe(clientName, aboutMe); err != nil {
			s.sendError(conn, err)
			return
		}
	}

	// Set for provider if specified
	if providerName != "" {
		if err := broker.SetProviderAboutMe(providerName, aboutMe); err != nil {
			s.sendError(conn, err)
			return
		}
	}

	if clientName == "" && providerName == "" {
		s.sendBadRequest(conn)
		return
	}

	s.sendOK(conn)
}

func (s *Server) handleLog(conn net.Conn, params map[string]string, broker *Broker) {
	s.GetUserLogs(conn, broker, 100)
}

// Lightning Network handlers

func (s *Server) handleBuyCredits(conn net.Conn, params map[string]string, username string) {
	// Check if Lightning is enabled
	if s.lightning == nil || !s.lightning.Enabled {
		s.sendError(conn, fmt.Errorf("lightning payments not enabled"))
		return
	}

	// Get requested package
	packageName := params["package"]
	if packageName == "" {
		s.sendBadRequest(conn)
		return
	}

	// Get pricing tier
	tier, exists := s.lightningCfg.Pricing[packageName]
	if !exists {
		s.sendError(conn, fmt.Errorf("invalid package: %s", packageName))
		return
	}

	// Create invoice based on provider
	description := fmt.Sprintf("Moustique Credits: %d requests", tier.Credits)
	orderID := fmt.Sprintf("%s-%d", username, time.Now().Unix())

	var invoice *LightningInvoice
	var responseData map[string]interface{}

	if s.lightning.Provider == "lnbits" {
		// Use LNBits
		expirySeconds := 3600
		invoiceResp, err := s.lightning.LNBitsClient.CreateInvoice(tier.Sats, description, expirySeconds)
		if err != nil {
			s.logger.Printf("Failed to create LNBits invoice: %v", err)
			s.sendError(conn, fmt.Errorf("failed to create invoice"))
			return
		}

		// Calculate expiry time (current time + expiry seconds)
		// Don't parse from response as it may be in different format
		now := time.Now()
		expiresAt := now.Add(time.Duration(expirySeconds) * time.Second).Unix()

		s.logger.Printf("Created LNBits invoice: payment_hash=%s, expires_at=%d (%s)",
			invoiceResp.PaymentHash, expiresAt, time.Unix(expiresAt, 0).Format(time.RFC3339))

		invoice = &LightningInvoice{
			ChargeID:   invoiceResp.PaymentHash,
			Username:   username,
			AmountSats: tier.Sats,
			Credits:    tier.Credits,
			Status:     "pending",
			Invoice:    invoiceResp.Bolt11,
			ExpiresAt:  expiresAt,
			CreatedAt:  now.Unix(),
			Processed:  false,
		}

		responseData = map[string]interface{}{
			"charge_id":   invoiceResp.PaymentHash,
			"invoice":     invoiceResp.Bolt11,
			"amount_sats": tier.Sats,
			"credits":     tier.Credits,
			"expires_at":  expiresAt,
		}
	} else {
		// Use OpenNode
		callbackURL := s.lightningCfg.WebhookURL
		chargeResp, err := s.lightning.OpenNodeClient.CreateCharge(tier.Sats, description, orderID, callbackURL)
		if err != nil {
			s.logger.Printf("Failed to create OpenNode charge: %v", err)
			s.sendError(conn, fmt.Errorf("failed to create invoice"))
			return
		}

		invoice = &LightningInvoice{
			ChargeID:   chargeResp.Data.ID,
			Username:   username,
			AmountSats: tier.Sats,
			Credits:    tier.Credits,
			Status:     "pending",
			Invoice:    chargeResp.Data.LightningInvoice.Payreq,
			ExpiresAt:  chargeResp.Data.LightningInvoice.ExpiresAt,
			CreatedAt:  time.Now().Unix(),
			Processed:  false,
		}

		responseData = map[string]interface{}{
			"charge_id":   chargeResp.Data.ID,
			"invoice":     chargeResp.Data.LightningInvoice.Payreq,
			"amount_sats": tier.Sats,
			"credits":     tier.Credits,
			"expires_at":  chargeResp.Data.LightningInvoice.ExpiresAt,
		}
	}

	// Store invoice in database
	if err := s.lightningDB.CreateInvoice(invoice); err != nil {
		s.logger.Printf("Failed to store invoice: %v", err)
		s.sendError(conn, fmt.Errorf("failed to create invoice"))
		return
	}

	// Publish system event for invoice created (subscription-based)
	if s.systemEventsBroker != nil {
		s.systemEventsBroker.PublishEvent("/system/event/invoice/created", formatJSON(map[string]interface{}{
			"username":    username,
			"package":     packageName,
			"credits":     tier.Credits,
			"amount_sats": tier.Sats,
			"charge_id":   invoice.ChargeID,
			"expires_at":  invoice.ExpiresAt,
			"timestamp":   invoice.CreatedAt,
		}))
	}

	// Return invoice to user
	s.sendPlainJSON(conn, responseData)
}

func (s *Server) handleCheckInvoice(conn net.Conn, params map[string]string, username string) {
	// Check if Lightning is enabled
	if s.lightning == nil || !s.lightning.Enabled {
		s.sendError(conn, fmt.Errorf("lightning payments not enabled"))
		return
	}

	chargeID := params["charge_id"]
	if chargeID == "" {
		s.sendBadRequest(conn)
		return
	}

	// Get invoice from database
	invoice, err := s.lightningDB.GetInvoice(chargeID)
	if err != nil {
		s.sendError(conn, err)
		return
	}

	// Verify it belongs to this user
	if invoice.Username != username {
		s.sendUnauthorized(conn, "Not your invoice")
		return
	}

	// If invoice is still pending, check if expired or paid
	if invoice.Status == "pending" {
		// Check if invoice has expired
		now := time.Now().Unix()
		if now > invoice.ExpiresAt {
			// Invoice expired - update status
			s.lightningDB.UpdateInvoiceStatus(invoice.ChargeID, "expired", 0)
			invoice.Status = "expired"
		} else {
			// Still valid - check with Lightning provider
			if s.lightning.Provider == "lnbits" {
				// Check with LNBits
				paid, err := s.lightning.LNBitsClient.CheckPayment(invoice.ChargeID)
				if err != nil {
					s.logger.Printf("Error checking LNBits payment: %v", err)
				} else if paid {
					// Payment confirmed! Process it
					s.processPayment(invoice)
				}
			} else if s.lightning.Provider == "opennode" {
				// Check with OpenNode
				chargeInfo, err := s.lightning.OpenNodeClient.GetCharge(invoice.ChargeID)
				if err != nil {
					s.logger.Printf("Error checking OpenNode charge: %v", err)
				} else if chargeInfo.Data.Status == "paid" {
					// Payment confirmed! Process it
					s.processPayment(invoice)
				}
			}
		}
	}

	// Return status (may have been updated above)
	s.sendPlainJSON(conn, map[string]interface{}{
		"charge_id":   invoice.ChargeID,
		"status":      invoice.Status,
		"amount_sats": invoice.AmountSats,
		"credits":     invoice.Credits,
		"paid_at":     invoice.PaidAt,
	})
}

// processPayment processes a paid Lightning invoice (updates status, grants credits)
func (s *Server) processPayment(invoice *LightningInvoice) {
	// Skip if already processed
	if invoice.Processed {
		return
	}

	paidAt := time.Now().Unix()

	// Update invoice status
	if err := s.lightningDB.UpdateInvoiceStatus(invoice.ChargeID, "paid", paidAt); err != nil {
		s.logger.Printf("Error updating invoice status: %v", err)
		return
	}

	// Grant credits to user
	if err := s.userAuth.AddCredits(invoice.Username, invoice.Credits); err != nil {
		s.logger.Printf("Error granting credits: %v", err)
		return
	}

	// Mark invoice as processed
	if err := s.lightningDB.MarkInvoiceProcessed(invoice.ChargeID); err != nil {
		s.logger.Printf("Error marking invoice as processed: %v", err)
		return
	}

	// Record transaction
	if err := s.lightningDB.AddTransaction(invoice.Username, invoice.Credits, "purchase", invoice.ChargeID, paidAt); err != nil {
		s.logger.Printf("Error recording transaction: %v", err)
	}

	// Update local invoice object so the response shows updated status
	invoice.Status = "paid"
	invoice.PaidAt = paidAt
	invoice.Processed = true

	s.logger.Printf("Payment processed: %s received %d credits (%d sats)", invoice.Username, invoice.Credits, invoice.AmountSats)

	// Publish system event for purchase (subscription-based)
	if s.systemEventsBroker != nil {
		message := formatJSON(map[string]interface{}{
			"username":    invoice.Username,
			"credits":     invoice.Credits,
			"amount_sats": invoice.AmountSats,
			"charge_id":   invoice.ChargeID,
			"paid_at":     formatNiceDateTime(paidAt),
			"timestamp":   paidAt,
		})
		s.systemEventsBroker.PublishEvent("/system/event/purchase/completed", message)
	}
}

// handleLNBitsWebhook handles webhook notifications from LNBits
func (s *Server) handleLNBitsWebhook(conn net.Conn, req *http.Request) {
	// Read POST body
	body, err := io.ReadAll(req.Body)
	if err != nil {
		s.logger.Printf("Error reading webhook body: %v", err)
		s.sendBadRequest(conn)
		return
	}

	// Parse JSON payload
	var payload struct {
		PaymentHash string `json:"payment_hash"`
		Pending     bool   `json:"pending"`
		Amount      int64  `json:"amount"` // in sats
		Memo        string `json:"memo"`
		Time        int64  `json:"time"`
	}

	if err := json.Unmarshal(body, &payload); err != nil {
		s.logger.Printf("Error parsing webhook JSON: %v", err)
		s.sendBadRequest(conn)
		return
	}

	s.logger.Printf("LNBits webhook received: payment_hash=%s pending=%v amount=%d", payload.PaymentHash, payload.Pending, payload.Amount)

	// If payment is not pending (i.e., it's paid), process it
	if !payload.Pending {
		// Find the invoice
		invoice, err := s.lightningDB.GetInvoice(payload.PaymentHash)
		if err != nil {
			s.logger.Printf("Webhook: invoice not found for payment_hash %s: %v", payload.PaymentHash, err)
			// Still return 200 OK to acknowledge receipt
			s.sendOK(conn)
			return
		}

		// Process the payment
		s.processPayment(invoice)
	}

	// Send 200 OK response
	s.sendOK(conn)
}

func (s *Server) handleGetCredits(conn net.Conn, params map[string]string, username string) {
	credits := s.userAuth.GetUserCredits(username)

	response := map[string]interface{}{
		"username":  username,
		"credits":   credits,
		"unlimited": credits == -1,
	}

	// Include packages if Lightning is enabled
	if s.lightning != nil && s.lightning.Enabled && s.lightningCfg != nil {
		packages := make(map[string]interface{})
		for name, tier := range s.lightningCfg.Pricing {
			packages[name] = map[string]interface{}{
				"credits": tier.Credits,
				"sats":    tier.Sats,
			}
		}
		response["packages"] = packages
	}

	s.sendPlainJSON(conn, response)
}

func (s *Server) handleGetPackages(conn net.Conn, params map[string]string, username string) {
	// Check if Lightning is enabled
	if s.lightning == nil || !s.lightning.Enabled {
		s.sendError(conn, fmt.Errorf("lightning payments not enabled"))
		return
	}

	// Return available packages
	packages := make(map[string]interface{})
	for name, tier := range s.lightningCfg.Pricing {
		packages[name] = map[string]interface{}{
			"credits": tier.Credits,
			"sats":    tier.Sats,
		}
	}

	s.sendPlainJSON(conn, map[string]interface{}{
		"packages": packages,
	})
}

func (s *Server) buildStatusPage(broker *Broker) string {
	stats := broker.GetStats()

	html := `<html>
<head><title>Moustique Status</title></head>
<body>
<h1>Moustique Status</h1>
<p>Version: ` + s.version + `</p>
<p>Started: ` + stats["started"].(string) + `</p>
<h2>Statistics</h2>
<pre>` + formatJSON(stats) + `</pre>
</body>
</html>`

	return html
}

// Admin handler methods

// validateSuperAdmin checks that the given credentials belong to the reserved
// "superadmin" user account, using the same UserAuth store as regular users
// (i.e. /admin login). There is no separate admin password.
func (s *Server) validateSuperAdmin(username, password string) bool {
	return username == superadminUsername && s.userAuth.ValidateUser(username, password)
}

func (s *Server) handleAdminListUsers(conn net.Conn, params map[string]string) {
	// Get all users with their stats
	type UserInfo struct {
		Username      string `json:"username"`
		Requests      int64  `json:"requests"`
		Messages      int64  `json:"messages"`
		Topics        int    `json:"topics"`
		Clients       int    `json:"clients"`
		RateLimit     int    `json:"rate_limit"`      // requests per minute, 0 = unlimited
		CurrentReqMin int    `json:"current_req_min"` // current requests in last minute
	}

	users := []UserInfo{}
	var totalRequests int64
	var totalMessages int64
	var totalRequestsLastMinute int64
	var totalMessagesLastMinute int64
	activeBrokers := 0
	now := time.Now().Unix()
	var minElapsedTime int64 = 60 // Start with max, find minimum elapsed time across brokers

	// Include public broker if it exists
	if s.brokerManager.defaultBroker != nil {
		broker := s.brokerManager.defaultBroker
		broker.mu.RLock()

		publicInfo := UserInfo{
			Username:      "public",
			Requests:      broker.requestCount,
			Messages:      broker.messagesProcessed,
			Topics:        len(broker.subscriptions),
			Clients:       len(broker.clients),
			RateLimit:     0, // public broker has no rate limit
			CurrentReqMin: 0,
		}

		// Aggregate totals
		totalRequests += broker.requestCount
		totalMessages += broker.messagesProcessed
		totalRequestsLastMinute += broker.minuteRequestCount
		totalMessagesLastMinute += broker.minuteMessageCount

		// Track elapsed time for accurate per-second calculation
		if broker.minuteRequestCountTimestamp > 0 {
			elapsed := now - broker.minuteRequestCountTimestamp
			if elapsed > 0 && elapsed < minElapsedTime {
				minElapsedTime = elapsed
			}
		}

		if broker.requestCount > 0 {
			activeBrokers++
		}

		broker.mu.RUnlock()
		users = append(users, publicInfo)
	}

	// Get list of users from UserAuth
	s.userAuth.mu.RLock()
	usernames := make([]string, 0, len(s.userAuth.users))
	for username := range s.userAuth.users {
		usernames = append(usernames, username)
	}
	s.userAuth.mu.RUnlock()

	// Get stats for each user
	for _, username := range usernames {
		broker := s.brokerManager.GetBroker(username)

		userInfo := UserInfo{
			Username:      username,
			RateLimit:     s.rateLimiter.GetUserLimit(username),
			CurrentReqMin: s.rateLimiter.GetUserRequestCount(username),
		}

		if broker != nil {
			broker.mu.RLock()
			userInfo.Requests = broker.requestCount
			userInfo.Messages = broker.messagesProcessed
			userInfo.Topics = len(broker.subscriptions)
			userInfo.Clients = len(broker.clients)

			// Aggregate totals
			totalRequests += broker.requestCount
			totalMessages += broker.messagesProcessed
			totalRequestsLastMinute += broker.minuteRequestCount
			totalMessagesLastMinute += broker.minuteMessageCount

			// Track elapsed time for accurate per-second calculation
			if broker.minuteRequestCountTimestamp > 0 {
				elapsed := now - broker.minuteRequestCountTimestamp
				if elapsed > 0 && elapsed < minElapsedTime {
					minElapsedTime = elapsed
				}
			}

			if broker.requestCount > 0 {
				activeBrokers++
			}

			broker.mu.RUnlock()
		}

		users = append(users, userInfo)
	}

	// Calculate actual per-second rates using actual elapsed time (not fixed 60s)
	if minElapsedTime == 0 {
		minElapsedTime = 1 // Avoid division by zero
	}
	requestsPerSecond := float64(totalRequestsLastMinute) / float64(minElapsedTime)
	messagesPerSecond := float64(totalMessagesLastMinute) / float64(minElapsedTime)

	response := map[string]interface{}{
		"users":               users,
		"total":               len(users),
		"total_requests":      totalRequests,
		"total_messages":      totalMessages,
		"requests_per_minute": totalRequestsLastMinute,
		"messages_per_minute": totalMessagesLastMinute,
		"requests_per_second": requestsPerSecond,
		"messages_per_second": messagesPerSecond,
		"active_brokers":      activeBrokers,
		"elapsed_seconds":     minElapsedTime, // Time window used for per-second calculation
	}

	s.sendJSON(conn, response)
}

func (s *Server) handleAdminAddUser(conn net.Conn, params map[string]string) {
	username := params["username"]
	password := params["password"]

	if username == "" || password == "" {
		s.sendBadRequest(conn)
		return
	}

	// Check if user already exists
	s.userAuth.mu.RLock()
	_, exists := s.userAuth.users[username]
	s.userAuth.mu.RUnlock()

	if exists {
		s.sendJSON(conn, map[string]string{
			"status":  "error",
			"message": fmt.Sprintf("User '%s' already exists", username),
		})
		return
	}

	// Add user
	if err := s.AddUser(username, password); err != nil {
		s.sendError(conn, err)
		return
	}

	s.sendJSON(conn, map[string]string{
		"status":  "success",
		"message": fmt.Sprintf("User '%s' created", username),
	})
}

func (s *Server) handleAdminDeleteUser(conn net.Conn, params map[string]string) {
	username := params["username"]
	if username == "" {
		s.sendBadRequest(conn)
		return
	}

	// Remove user from UserAuth
	s.userAuth.mu.Lock()
	delete(s.userAuth.users, username)
	s.userAuth.mu.Unlock()

	// Save updated users
	if err := s.userAuth.Save(); err != nil {
		s.logger.Printf("Failed to save users after deletion: %v", err)
	}

	s.sendJSON(conn, map[string]string{
		"status":  "success",
		"message": fmt.Sprintf("User '%s' deleted", username),
	})
}

func (s *Server) handleAdminSetRateLimit(conn net.Conn, params map[string]string) {
	username := params["username"]
	limitStr := params["limit"]

	if username == "" || limitStr == "" {
		s.sendBadRequest(conn)
		return
	}

	limit, err := strconv.Atoi(limitStr)
	if err != nil || limit < 0 {
		s.sendJSON(conn, map[string]string{
			"status":  "error",
			"message": "Invalid limit value (must be >= 0, 0 = unlimited)",
		})
		return
	}

	s.rateLimiter.SetUserLimit(username, limit)

	msg := fmt.Sprintf("Rate limit set to %d req/min for user '%s'", limit, username)
	if limit == 0 {
		msg = fmt.Sprintf("Rate limit removed (unlimited) for user '%s'", username)
	}

	s.sendJSON(conn, map[string]interface{}{
		"status":   "success",
		"message":  msg,
		"username": username,
		"limit":    limit,
	})
}

func (s *Server) handleAdminGetRateLimit(conn net.Conn, params map[string]string) {
	username := params["username"]

	if username == "" {
		s.sendBadRequest(conn)
		return
	}

	limit := s.rateLimiter.GetUserLimit(username)
	count := s.rateLimiter.GetUserRequestCount(username)

	s.sendJSON(conn, map[string]interface{}{
		"status":        "success",
		"username":      username,
		"limit":         limit,
		"current_count": count,
	})
}

func (s *Server) handleAdminAllClients(conn net.Conn, params map[string]string) {
	type ClientInfo struct {
		Username  string `json:"username"`
		ClientID  string `json:"client_id"`
		IP        string `json:"ip"`
		Connected string `json:"connected"`
		Requests  int    `json:"requests"`
	}

	var allClients []ClientInfo

	s.brokerManager.mu.RLock()
	for username, broker := range s.brokerManager.brokers {
		clients := broker.GetClients()
		for _, client := range clients {
			allClients = append(allClients, ClientInfo{
				Username:  username,
				ClientID:  client.Name,
				IP:        client.IP,
				Connected: client.FirstSeenNiceDatetime,
				Requests:  client.RequestCounter,
			})
		}
	}
	s.brokerManager.mu.RUnlock()

	s.sendJSON(conn, map[string]interface{}{
		"clients": allClients,
		"total":   len(allClients),
	})
}

// handleAdminAllCrooks aggregates the fail2ban "crooks" (suspicious/banned IPs)
// tracked by every broker (crooks are tracked per-broker, so this merges them
// for a global view on the superadmin panel).
func (s *Server) handleAdminAllCrooks(conn net.Conn, params map[string]string) {
	type CrookEntry struct {
		*CrookInfo
		Username string `json:"username"`
	}

	var allCrooks []CrookEntry

	s.brokerManager.mu.RLock()
	if s.brokerManager.defaultBroker != nil {
		for _, crook := range s.brokerManager.defaultBroker.GetCrooks() {
			allCrooks = append(allCrooks, CrookEntry{CrookInfo: crook, Username: "public"})
		}
	}
	for username, broker := range s.brokerManager.brokers {
		for _, crook := range broker.GetCrooks() {
			allCrooks = append(allCrooks, CrookEntry{CrookInfo: crook, Username: username})
		}
	}
	s.brokerManager.mu.RUnlock()

	s.sendJSON(conn, map[string]interface{}{
		"crooks": allCrooks,
		"total":  len(allCrooks),
	})
}

func (s *Server) handleAdminAllIPs(conn net.Conn, params map[string]string) {
	type IPInfo struct {
		IP           string   `json:"ip"`
		Usernames    []string `json:"usernames"`
		LastSeen     string   `json:"last_seen"`
		Requests     int64    `json:"requests"`
		ActiveClient bool     `json:"active_client"`
	}

	// Get all IPs from global stats
	allIPStats := s.ipStats.GetAllIPs()

	// Create a map to track which IPs have active clients
	activeIPs := make(map[string]map[string]bool) // IP -> username -> true

	// Collect active clients from all brokers
	s.brokerManager.mu.RLock()
	for username, broker := range s.brokerManager.brokers {
		clients := broker.GetClients()
		for _, client := range clients {
			if client.IP != "" {
				if activeIPs[client.IP] == nil {
					activeIPs[client.IP] = make(map[string]bool)
				}
				activeIPs[client.IP][username] = true
			}
		}
	}
	s.brokerManager.mu.RUnlock()

	// Build response
	var allIPs []IPInfo
	for _, ipStat := range allIPStats {
		usernames := []string{}
		if users, hasActive := activeIPs[ipStat.IP]; hasActive {
			for username := range users {
				usernames = append(usernames, username)
			}
		}

		allIPs = append(allIPs, IPInfo{
			IP:           ipStat.IP,
			Usernames:    usernames,
			LastSeen:     ipStat.LastSeenString,
			Requests:     ipStat.RequestCount,
			ActiveClient: len(usernames) > 0,
		})
	}

	s.sendJSON(conn, map[string]interface{}{
		"ips":   allIPs,
		"total": len(allIPs),
	})
}

// Response helpers

// CORS headers for cross-origin requests (landing page on port 80 calling API on port 33334)
func (s *Server) writeCORSHeaders(conn net.Conn) {
	fmt.Fprintf(conn, "Access-Control-Allow-Origin: *\r\n")
	fmt.Fprintf(conn, "Access-Control-Allow-Methods: GET, POST, PUT, DELETE, OPTIONS\r\n")
	fmt.Fprintf(conn, "Access-Control-Allow-Headers: Content-Type, Authorization\r\n")
	fmt.Fprintf(conn, "Access-Control-Max-Age: 86400\r\n")
}

func (s *Server) sendCORSPreflight(conn net.Conn) {
	fmt.Fprintf(conn, "HTTP/1.1 204 No Content\r\n")
	s.writeCORSHeaders(conn)
	fmt.Fprintf(conn, "Content-Length: 0\r\n")
	fmt.Fprintf(conn, "\r\n")
}

func (s *Server) sendOK(conn net.Conn) {
	fmt.Fprintf(conn, "HTTP/1.0 200 OK\r\n")
	s.writeCORSHeaders(conn)
	fmt.Fprintf(conn, "Connection: close\r\n")
	fmt.Fprintf(conn, "Content-Length: 0\r\n")
	fmt.Fprintf(conn, "\r\n")
}

func (s *Server) sendJSON(conn net.Conn, data interface{}) {
	jsonData, err := json.Marshal(data)
	if err != nil {
		s.sendError(conn, err)
		return
	}

	encoded := encodeROT13Base64(string(jsonData))

	fmt.Fprintf(conn, "HTTP/1.1 200 OK\r\n")
	s.writeCORSHeaders(conn)
	fmt.Fprintf(conn, "Connection: close\r\n")
	fmt.Fprintf(conn, "Keep-Alive: timeout=15, max=500\r\n")
	fmt.Fprintf(conn, "Content-Type: text/plain; charset=utf-8\r\n")
	fmt.Fprintf(conn, "Content-Length: %d\r\n", len(encoded))
	fmt.Fprintf(conn, "\r\n")
	fmt.Fprintf(conn, "%s", encoded)
}

// writeJSON is sendJSON as a single write whose error is returned.
func (s *Server) writeJSON(conn net.Conn, data interface{}) error {
	jsonData, err := json.Marshal(data)
	if err != nil {
		s.sendError(conn, err)
		return err
	}

	encoded := encodeROT13Base64(string(jsonData))

	var buf bytes.Buffer
	fmt.Fprintf(&buf, "HTTP/1.1 200 OK\r\n")
	fmt.Fprintf(&buf, "Access-Control-Allow-Origin: *\r\n")
	fmt.Fprintf(&buf, "Access-Control-Allow-Methods: GET, POST, PUT, DELETE, OPTIONS\r\n")
	fmt.Fprintf(&buf, "Access-Control-Allow-Headers: Content-Type, Authorization\r\n")
	fmt.Fprintf(&buf, "Access-Control-Max-Age: 86400\r\n")
	fmt.Fprintf(&buf, "Connection: close\r\n")
	fmt.Fprintf(&buf, "Content-Type: text/plain; charset=utf-8\r\n")
	fmt.Fprintf(&buf, "Content-Length: %d\r\n", len(encoded))
	fmt.Fprintf(&buf, "\r\n")
	buf.WriteString(encoded)
	_, err = conn.Write(buf.Bytes())
	return err
}

// sendPlainJSON sends plain JSON (without ROT13+base64 encoding) for API endpoints
func (s *Server) sendPlainJSON(conn net.Conn, data interface{}) {
	jsonData, err := json.Marshal(data)
	if err != nil {
		s.sendError(conn, err)
		return
	}

	fmt.Fprintf(conn, "HTTP/1.1 200 OK\r\n")
	s.writeCORSHeaders(conn)
	fmt.Fprintf(conn, "Connection: close\r\n")
	fmt.Fprintf(conn, "Content-Type: application/json\r\n")
	fmt.Fprintf(conn, "Content-Length: %d\r\n", len(jsonData))
	fmt.Fprintf(conn, "\r\n")
	fmt.Fprintf(conn, "%s", jsonData)
}

func (s *Server) sendHTML(conn net.Conn, html string) {
	fmt.Fprintf(conn, "HTTP/1.0 200 OK\r\n")
	fmt.Fprintf(conn, "Content-Type: text/html\r\n")
	fmt.Fprintf(conn, "\r\n")
	fmt.Fprintf(conn, "%s", html)
}

func (s *Server) sendSVG(conn net.Conn, svg string) {
	fmt.Fprintf(conn, "HTTP/1.0 200 OK\r\n")
	fmt.Fprintf(conn, "Content-Type: image/svg+xml\r\n")
	fmt.Fprintf(conn, "Content-Length: %d\r\n", len(svg))
	fmt.Fprintf(conn, "\r\n")
	fmt.Fprintf(conn, "%s", svg)
}

func (s *Server) sendPNG(conn net.Conn, png []byte) {
	fmt.Fprintf(conn, "HTTP/1.0 200 OK\r\n")
	fmt.Fprintf(conn, "Content-Type: image/png\r\n")
	fmt.Fprintf(conn, "Content-Length: %d\r\n", len(png))
	fmt.Fprintf(conn, "\r\n")
	conn.Write(png)
}

func (s *Server) sendText(conn net.Conn, text string) {
	fmt.Fprintf(conn, "HTTP/1.0 200 OK\r\n")
	fmt.Fprintf(conn, "Content-Type: text/plain\r\n")
	fmt.Fprintf(conn, "Content-Length: %d\r\n", len(text))
	fmt.Fprintf(conn, "\r\n")
	fmt.Fprintf(conn, "%s", text)
}

func (s *Server) sendJS(conn net.Conn, js string) {
	fmt.Fprintf(conn, "HTTP/1.0 200 OK\r\n")
	s.writeCORSHeaders(conn)
	fmt.Fprintf(conn, "Content-Type: application/javascript; charset=utf-8\r\n")
	fmt.Fprintf(conn, "Cache-Control: public, max-age=3600\r\n")
	fmt.Fprintf(conn, "Content-Length: %d\r\n", len(js))
	fmt.Fprintf(conn, "\r\n")
	fmt.Fprintf(conn, "%s", js)
}

func (s *Server) sendNotFound(conn net.Conn) {
	fmt.Fprintf(conn, "HTTP/1.0 404 Not Found\r\n")
	fmt.Fprintf(conn, "\r\n")
	fmt.Fprintf(conn, "<html><body>404 Not Found</body></html>")
}

func (s *Server) sendBadRequest(conn net.Conn) {
	fmt.Fprintf(conn, "HTTP/1.1 400 Bad Request\r\n")
	s.writeCORSHeaders(conn)
	fmt.Fprintf(conn, "Content-Type: text/plain\r\n")
	fmt.Fprintf(conn, "\r\n")
	fmt.Fprintf(conn, "Invalid request\n")
}

func (s *Server) sendUnauthorized(conn net.Conn, message string) {
	fmt.Fprintf(conn, "HTTP/1.1 401 Unauthorized\r\n")
	s.writeCORSHeaders(conn)
	fmt.Fprintf(conn, "Content-Type: text/plain\r\n")
	fmt.Fprintf(conn, "\r\n")
	fmt.Fprintf(conn, "Access denied: %s\n", message)
}

func (s *Server) sendError(conn net.Conn, err error) {
	fmt.Fprintf(conn, "HTTP/1.0 500 Internal Server Error\r\n")
	s.writeCORSHeaders(conn)
	fmt.Fprintf(conn, "\r\n")
	fmt.Fprintf(conn, "Error: %v", err)
}

func (s *Server) sendErrorWithStatus(conn net.Conn, statusCode int, message string) {
	statusText := "Error"
	switch statusCode {
	case 413:
		statusText = "Request Entity Too Large"
	case 429:
		statusText = "Too Many Requests"
	}
	fmt.Fprintf(conn, "HTTP/1.0 %d %s\r\n", statusCode, statusText)
	s.writeCORSHeaders(conn)
	fmt.Fprintf(conn, "Connection: close\r\n")
	fmt.Fprintf(conn, "\r\n")
	fmt.Fprintf(conn, "%s", message)
}

func formatJSON(data interface{}) string {
	jsonData, _ := json.MarshalIndent(data, "", "  ")
	return string(jsonData)
}
