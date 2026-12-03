package gouno

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	_ "github.com/lib/pq"
	"github.com/redis/go-redis/v9"
	"github.com/rushairer/blog-backend/config"
	"github.com/rushairer/blog-backend/internal/access"
	agentservice "github.com/rushairer/blog-backend/internal/agent"
	agentcontroller "github.com/rushairer/blog-backend/internal/agent/controller"
	agentrepository "github.com/rushairer/blog-backend/internal/agent/repository"
	"github.com/rushairer/blog-backend/internal/authbff"
	communityrepository "github.com/rushairer/blog-backend/internal/community/repository"
	communityservice "github.com/rushairer/blog-backend/internal/community/service"
	"github.com/rushairer/blog-backend/internal/connector"
	connectorcontroller "github.com/rushairer/blog-backend/internal/connector/controller"
	"github.com/rushairer/blog-backend/internal/dbtx"
	externalcontroller "github.com/rushairer/blog-backend/internal/externalcapability/controller"
	externalrepository "github.com/rushairer/blog-backend/internal/externalcapability/repository"
	externalservice "github.com/rushairer/blog-backend/internal/externalcapability/service"
	"github.com/rushairer/blog-backend/internal/knowledge"
	knowledgecontroller "github.com/rushairer/blog-backend/internal/knowledge/controller"
	"github.com/rushairer/blog-backend/internal/media"
	mediarepository "github.com/rushairer/blog-backend/internal/media/repository"
	mediaservice "github.com/rushairer/blog-backend/internal/media/service"
	notificationrepository "github.com/rushairer/blog-backend/internal/notification/repository"
	"github.com/rushairer/blog-backend/internal/operations"
	operationscontroller "github.com/rushairer/blog-backend/internal/operations/controller"
	pagerepository "github.com/rushairer/blog-backend/internal/page/repository"
	pageservice "github.com/rushairer/blog-backend/internal/page/service"
	postrepository "github.com/rushairer/blog-backend/internal/post/repository"
	postservice "github.com/rushairer/blog-backend/internal/post/service"
	providerrepository "github.com/rushairer/blog-backend/internal/provider/repository"
	"github.com/rushairer/blog-backend/internal/ratelimit"
	"github.com/rushairer/blog-backend/internal/secretbox"
	siterepository "github.com/rushairer/blog-backend/internal/site/repository"
	siteservice "github.com/rushairer/blog-backend/internal/site/service"
	"github.com/rushairer/blog-backend/internal/starterpack"
	taxonomyrepository "github.com/rushairer/blog-backend/internal/taxonomy/repository"
	taxonomyservice "github.com/rushairer/blog-backend/internal/taxonomy/service"
	"github.com/rushairer/blog-backend/internal/tool"
	workflowservice "github.com/rushairer/blog-backend/internal/workflow"
	workflowcontroller "github.com/rushairer/blog-backend/internal/workflow/controller"
	workflowrepository "github.com/rushairer/blog-backend/internal/workflow/repository"
	"github.com/rushairer/blog-backend/middleware"
	"github.com/rushairer/blog-backend/router"
	"github.com/rushairer/blog-backend/utility"
	gounoAuth "github.com/rushairer/gouno/auth"
	gounoMiddleware "github.com/rushairer/gouno/middleware"
	"github.com/spf13/cobra"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

var webCmd = &cobra.Command{
	Use: "web",
	Run: startWebServer,
}

const (
	aiTextRequestTimeout  = 120 * time.Second
	aiImageRequestTimeout = 300 * time.Second
)

func init() {
	webCmd.Flags().StringP("config_path", "c", "./config", "config file path")
	webCmd.Flags().StringP("address", "a", "0.0.0.0", "address to listen on")
	webCmd.Flags().StringP("port", "p", "8080", "port to listen on")
	webCmd.Flags().BoolP("debug", "d", false, "debug mode")
	webCmd.Flags().StringP("env", "e", "production", "env: development, test, production")
}

func startWebServer(cmd *cobra.Command, args []string) {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	configPath := cmd.Flag("config_path").Value.String()
	env := cmd.Flag("env").Value.String()
	for _, secretEnv := range [][2]string{{"GOUNO_AI_WEBHOOK_SECRET", "GOUNO_AI_WEBHOOK_SECRET_FILE"}} {
		if err := loadSecretFileIntoEnv(secretEnv[0], secretEnv[1]); err != nil {
			log.Fatalf("load %s: %v", secretEnv[0], err)
		}
	}

	configManager, err := config.NewConfigManager(cmd, configPath, env)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	globalConfig := configManager.Config()

	if globalConfig.WebServerConfig.Debug {
		gin.SetMode(gin.DebugMode)
	} else {
		gin.SetMode(gin.ReleaseMode)
	}

	loggerLevel := zap.NewAtomicLevelAt(zapcore.Level(globalConfig.LogConfig.Level))
	logger := utility.NewLogger(loggerLevel)
	logger.Sugar().Info("starting web server...")

	// init db
	dbConfig := globalConfig.DatabaseConfig.GetDefaultDriver()
	if dbConfig == nil {
		log.Fatalf("default database driver not found")
	}

	db, err := sql.Open(dbConfig.Driver, dbConfig.DSN)
	if err != nil {
		log.Fatalf("open database connection: %v", err)
	}
	defer db.Close()

	// Wait for db to be ready in Docker container
	for i := 0; i < 10; i++ {
		err = db.Ping()
		if err == nil {
			break
		}
		logger.Sugar().Warnf("database not ready, retrying in 2s... (error: %v)", err)
		time.Sleep(2 * time.Second)
	}
	if err != nil {
		log.Fatalf("ping database: %v", err)
	}

	bootstrapDatabase(db, logger)
	jwksURL := os.Getenv("SSO_JWKS_URL")
	if jwksURL == "" {
		if issuer := strings.TrimRight(os.Getenv("SSO_TOKEN_ISSUER"), "/"); issuer != "" {
			jwksURL = issuer + "/.well-known/jwks.json"
		} else {
			jwksURL = "http://localhost:8088/.well-known/jwks.json"
		}
	}
	authOptions := middleware.AuthOptions{
		Issuer:   os.Getenv("SSO_TOKEN_ISSUER"),
		Audience: os.Getenv("SSO_TOKEN_AUDIENCE"),
		ClientID: os.Getenv("SSO_CLIENT_ID"),
	}

	engine := gin.New()
	if err := engine.SetTrustedProxies(globalConfig.WebServerConfig.TrustedProxies); err != nil {
		log.Fatalf("invalid trusted proxies configuration: %v", err)
	}
	engine.Use(
		gin.LoggerWithFormatter(middleware.SafeAccessLogFormatter),
		func(ctx *gin.Context) {
			ctx.Set("logger", logger)
			ctx.Next()
		},
		middleware.RecoveryMiddleware(),
		middleware.SecurityHeadersMiddleware(!globalConfig.WebServerConfig.Debug),
		middleware.TimeoutMiddlewareWithOverrides(globalConfig.WebServerConfig.RequestTimeout, map[string]time.Duration{
			"/api/admin/provider-profiles/:id/test": aiTextRequestTimeout,
			"/api/admin/ai-workflows/draft":         aiTextRequestTimeout,
			"/api/admin/ai-draft-assist":            aiTextRequestTimeout,
			"/api/admin/ai-generate-image":          aiImageRequestTimeout,
			"/api/admin/ai-index/evaluate":          aiTextRequestTimeout,
			"/api/admin/ai-index/search":            aiTextRequestTimeout,
			"/api/admin/ai-index/rebuild":           aiTextRequestTimeout,
		}),
		middleware.SkipPathPrefixes(
			gounoMiddleware.RateLimitMiddleware(
				ctx,
				globalConfig.WebServerConfig.RateLimitPerMinute,
				time.Minute,
			),
			"/api/external/v1/",
		),
	)
	newApplication(ctx, applicationConfig{
		Global: globalConfig, Env: env, DB: db, Engine: engine, Logger: logger,
		JWKSURL: jwksURL, AuthOptions: authOptions,
	})

	httpServer := &http.Server{
		Addr:              fmt.Sprintf("%s:%s", globalConfig.WebServerConfig.Address, globalConfig.WebServerConfig.Port),
		IdleTimeout:       globalConfig.WebServerConfig.IdleTimeout,
		WriteTimeout:      globalConfig.WebServerConfig.WriteTimeout,
		ReadTimeout:       globalConfig.WebServerConfig.ReadTimeout,
		ReadHeaderTimeout: globalConfig.WebServerConfig.ReadHeaderTimeout,
		Handler:           engine,
	}

	logger.Sugar().Infof("web server listening on %s", httpServer.Addr)
	logger.Sugar().Info("press Ctrl+C to exit")

	go func() {
		if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("listen: %s\n", err)
		}
	}()

	<-ctx.Done()

	// Restore default behavior on the interrupt signal and notify user of shutdown.
	stop()
	logger.Sugar().Info("shutting down gracefully, press Ctrl+C again to force")

	// The context is used to inform the server it has 5 seconds to finish
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := httpServer.Shutdown(ctx); err != nil {
		log.Fatalf("server forced to shutdown: %v", err)
	}

	// Close

	logger.Sugar().Info("server exiting")
}

type applicationConfig struct {
	Global      config.GoUnoConfig
	Env         string
	DB          *sql.DB
	Engine      *gin.Engine
	Logger      *zap.Logger
	JWKSURL     string
	AuthOptions middleware.AuthOptions
}

// newApplication is the sole composition root for repositories, services,
// workers, controllers and router dependencies.
func newApplication(ctx context.Context, cfg applicationConfig) {
	visitorSecret := readSecretFromFileOrEnv(os.Getenv("BLOG_VISITOR_SECRET_FILE"), os.Getenv("BLOG_VISITOR_SECRET"))
	if cfg.Env == "production" && visitorSecret == "" {
		log.Fatal("BLOG_VISITOR_SECRET is required in production")
	}
	if cfg.Env == "production" && cfg.Global.AIAgentConfig.Enabled && !workflowcontroller.ValidWebhookSecret(os.Getenv("GOUNO_AI_WEBHOOK_SECRET")) {
		log.Fatal("GOUNO_AI_WEBHOOK_SECRET must be at least 32 characters in production when AI Agents are enabled")
	}
	mediaDir := os.Getenv("BLOG_MEDIA_DIR")
	if mediaDir == "" {
		mediaDir = "./data/media"
	}
	if err := configureMediaS3Credentials(cfg.Env); err != nil {
		log.Fatalf("configure S3 media credentials: %v", err)
	}
	mediaStore, err := media.FromEnvironment(ctx, mediaDir)
	if err != nil {
		log.Fatalf("configure media storage: %v", err)
	}

	var bffClient *authbff.Client
	if enabled, parseErr := strconv.ParseBool(os.Getenv("BLOG_BFF_ENABLED")); parseErr == nil && enabled {
		redisOptions, parseErr := redis.ParseURL(cfg.Global.RedisConfig.DSN)
		if parseErr != nil {
			log.Fatalf("configure Blog BFF Redis: %v", parseErr)
		}
		redisClient := redis.NewClient(redisOptions)
		if parseErr = redisClient.Ping(ctx).Err(); parseErr != nil {
			log.Fatalf("connect Blog BFF Redis: %v", parseErr)
		}
		primitive, parseErr := authbff.LoadAEAD(os.Getenv("BLOG_BFF_TINK_KEYSET_PATH"))
		if parseErr != nil {
			log.Fatalf("load Blog BFF Tink keyset: %v", parseErr)
		}
		clientSecret := readSecretFromFileOrEnv(os.Getenv("BLOG_OIDC_CLIENT_SECRET_FILE"), os.Getenv("BLOG_OIDC_CLIENT_SECRET"))
		bffConfig := authbff.Config{
			Issuer: os.Getenv("BLOG_OIDC_ISSUER"), ClientID: os.Getenv("BLOG_OIDC_CLIENT_ID"),
			ClientSecret: clientSecret, RedirectURL: os.Getenv("BLOG_OIDC_REDIRECT_URL"),
			PostLogoutURL: os.Getenv("BLOG_OIDC_POST_LOGOUT_URL"), Resource: os.Getenv("BLOG_OIDC_RESOURCE"),
			Scopes: strings.Fields(os.Getenv("BLOG_OIDC_SCOPES")), TinkKeysetPath: os.Getenv("BLOG_BFF_TINK_KEYSET_PATH"),
		}
		store, storeErr := authbff.NewStore(redisClient, primitive, "blog:auth:v1")
		if storeErr != nil {
			log.Fatalf("configure Blog BFF store: %v", storeErr)
		}
		bffClient, parseErr = authbff.NewClient(ctx, bffConfig, store, nil)
		if parseErr != nil {
			log.Fatalf("configure Blog BFF OIDC client: %v", parseErr)
		}
	} else {
		if parseErr != nil && os.Getenv("BLOG_BFF_ENABLED") != "" {
			log.Fatalf("BLOG_BFF_ENABLED must be a boolean: %v", parseErr)
		}
		if cfg.Env == "production" {
			log.Fatal("BLOG_BFF_ENABLED must be true in production")
		}
	}

	transactor := dbtx.NewTransactor(cfg.DB, cfg.Logger)
	postRepo := postrepository.NewPostRepository(cfg.DB)
	postSvc := postservice.NewPostService(postRepo)
	pageSvc := pageservice.NewPageService(pagerepository.NewPageRepository(cfg.DB))
	taxonomySvc := taxonomyservice.New(taxonomyrepository.New(cfg.DB))
	siteSvc := siteservice.New(siterepository.New(cfg.DB))
	communitySvc := communityservice.NewCommunityService(communityrepository.NewCommunityRepository(cfg.DB), postRepo)
	mediaSvc := mediaservice.New(mediarepository.New(cfg.DB))
	analyticsSvc := newAnalyticsService(cfg.DB)
	recommendationSvc := newRecommendationService(cfg.DB)
	postVersionSvc := newPostVersionService(cfg.DB, transactor, postRepo)
	postservice.StartScheduledPublisher(ctx, postSvc, cfg.Logger)

	var agentCtrl *agentcontroller.Controller
	var knowledgeCtrl *knowledgecontroller.Controller
	var connectorCtrl *connectorcontroller.Controller
	var externalCtrl *externalcontroller.Controller
	var operationsCtrl *operationscontroller.Controller
	var workflowCtrl *workflowcontroller.Controller
	var toolRegistry *tool.Registry
	if cfg.Global.AIAgentConfig.Enabled {
		secrets, err := secretbox.NewKeyring(
			readSecretFromFileOrEnv(os.Getenv("BLOG_AGENT_MASTER_KEY_FILE"), os.Getenv("BLOG_AGENT_MASTER_KEY")),
			os.Getenv("BLOG_AGENT_MASTER_KEY_VERSION"),
			readOptionalSecretFromFileOrEnv(os.Getenv("BLOG_AGENT_PREVIOUS_MASTER_KEYS_FILE"), os.Getenv("BLOG_AGENT_PREVIOUS_MASTER_KEYS")),
		)
		if err != nil {
			log.Fatalf("configure AI Agent secret encryption: %v", err)
		}
		agentDefinitionRepo := agentrepository.NewDefinitionRepository(cfg.DB)
		agentSkillRepo := agentrepository.NewSkillRepository(cfg.DB)
		providerRepo := providerrepository.New(cfg.DB)
		workflowStarterRepo := workflowrepository.NewStarterRepository()
		starterPackCoordinator := starterpack.NewCoordinator(transactor, providerRepo, agentSkillRepo, agentDefinitionRepo, workflowStarterRepo)
		notificationRepo := notificationrepository.NewSystemNotificationRepository(cfg.DB)
		agentRunRepo := agentrepository.NewRunRepository(cfg.DB)
		agentApprovalRepo := agentrepository.NewApprovalRepository(cfg.DB)
		agentMediaCandidateRepo := agentrepository.NewMediaCandidateRepository(cfg.DB)
		workflowInteractionRepo := workflowrepository.NewInteractionRepository(cfg.DB)
		workflowScopeRepo := workflowrepository.NewScopeRepository(cfg.DB)
		runLifecycle := agentservice.NewRunLifecycle(transactor, agentRunRepo, agentMediaCandidateRepo)
		generationAuditRepo := agentrepository.NewGenerationAuditRepository(cfg.DB)
		knowledgeSvc := knowledge.NewService(cfg.DB, secrets, cfg.Global.AIAgentConfig.AllowedHosts, cfg.Logger, transactor)
		knowledgeSvc.Start(ctx)
		knowledgeCtrl = knowledgecontroller.New(knowledgeSvc)
		toolRegistry = tool.NewBlogRegistry(postSvc, communitySvc, pageSvc, knowledgeSvc)
		tool.BindKnowledge(toolRegistry, knowledgeSvc)
		tool.BindAnalytics(toolRegistry, analyticsSvc)
		operationsSvc := operations.NewService(cfg.DB, toolRegistry, cfg.Logger, transactor)
		operationsSvc.ConfigureGovernanceRepositories(agentRunRepo, agentApprovalRepo, postSvc)
		if err := operationsSvc.RegisterTools(); err != nil {
			log.Fatalf("register AI operations tools: %v", err)
		}
		operationsSvc.Start(ctx)
		operationsCtrl = operationscontroller.New(operationsSvc)
		management := agentservice.NewManagementService(
			agentservice.ManagementServiceDependencies{
				Providers: providerRepo, Agents: agentDefinitionRepo, Skills: agentSkillRepo,
				Notifications: notificationRepo, StarterPack: starterPackCoordinator,
			},
			secrets, cfg.Global.AIAgentConfig.AllowedHosts,
			toolRegistry.AgentNames(), toolRegistry.ProposalNames(),
		)
		if created, err := management.BootstrapStarterPack(ctx); err != nil {
			log.Fatalf("reconcile AI workspace starter pack: %v", err)
		} else if created > 0 {
			cfg.Logger.Info("Reconciled AI workspace starter Agents", zap.Int("created", created))
		}
		runner := agentservice.NewRunner(agentservice.RunnerDependencies{
			Runs: agentRunRepo, Approvals: agentApprovalRepo, WorkflowScopes: workflowScopeRepo,
			MediaCandidates: agentMediaCandidateRepo, Notifications: notificationRepo, Lifecycle: runLifecycle, Logger: cfg.Logger,
		}, management, toolRegistry, postSvc)
		generation := agentservice.NewGenerationService(generationAuditRepo, management, mediaSvc, mediaStore)
		approvals := agentservice.NewApprovalService(agentservice.ApprovalServiceDependencies{
			Approvals: agentApprovalRepo, MediaCandidates: agentMediaCandidateRepo, MediaGeneration: agentMediaCandidateRepo,
			WorkflowInteractions: workflowInteractionRepo, WorkflowEvents: workflowInteractionRepo, Effects: operationsSvc, Transactor: transactor,
			Posts: postSvc, Pages: pageSvc, PostVersions: postVersionSvc, MediaAssets: mediaSvc, MediaStore: mediaStore, Generation: generation,
		})
		workflowLifecycleRepo := workflowrepository.NewRunLifecycleRepository()
		workflowLifecycle := workflowservice.NewRunLifecycle(transactor, workflowLifecycleRepo, agentRunRepo, agentMediaCandidateRepo)
		workflowMediaRunRepo := workflowrepository.NewMediaRunRepository()
		workflowMediaRuns := workflowservice.NewMediaRunCoordinator(transactor, workflowMediaRunRepo, agentMediaCandidateRepo)
		workflowAdmissionRepo := workflowrepository.NewRunAdmissionRepository(cfg.DB)
		workflowAdmission := workflowservice.NewRunAdmissionCoordinator(transactor, workflowAdmissionRepo)
		workflowDispatchRepo := workflowrepository.NewDispatchRepository(cfg.DB)
		workflowDispatch := workflowservice.NewDispatchCoordinator(transactor, workflowDispatchRepo)
		workflowExecutionRepo := workflowrepository.NewExecutionRepository(cfg.DB)
		workflowExecution := workflowservice.NewExecutionCoordinator(transactor, workflowExecutionRepo, workflowInteractionRepo)
		workflowDefinitionRepo := workflowrepository.NewDefinitionRepository(cfg.DB)
		workflowRunReads := workflowrepository.NewRunReadRepository(cfg.DB)
		workflowMetrics := workflowrepository.NewMetricsRepository(cfg.DB)
		workflowCatalog := workflowservice.NewResourceCatalog(cfg.DB)
		workflowSvc := workflowservice.NewService(workflowDefinitionRepo, workflowRunReads, workflowMetrics, workflowCatalog, runner, management, toolRegistry, workflowLifecycle, workflowMediaRuns, workflowAdmission, workflowDispatch, workflowExecution, agentApprovalRepo)
		workflowInteractions := workflowservice.NewInteractionService(workflowInteractionRepo, workflowSvc)
		workflowCtrl = workflowcontroller.New(workflowSvc, workflowInteractions, management, toolRegistry, ctx)
		workflowSvc.StartScheduler(ctx, cfg.Global.AIAgentConfig.SchedulerInterval)
		connectorSvc := connector.NewService(cfg.DB, secrets, transactor, os.Getenv("BLOG_CONNECTOR_OAUTH_REDIRECT_URL"))
		agentCtrl = agentcontroller.New(agentcontroller.Options{
			Management: management, Runner: runner, Approvals: approvals, Tools: toolRegistry,
			WorkerCtx: ctx, Workflows: workflowSvc, Generation: generation,
		})
		connectorCtrl = connectorcontroller.New(connectorcontroller.Options{
			Connectors: connectorSvc,
		})
		agentservice.NewScheduler(agentDefinitionRepo, runner, cfg.Global.AIAgentConfig.SchedulerInterval, cfg.Logger).Start(ctx)
	}

	if toolRegistry == nil {
		toolRegistry = tool.NewBlogRegistry(postSvc, communitySvc, pageSvc, nil)
		tool.BindAnalytics(toolRegistry, analyticsSvc)
	}
	var externalLimiter ratelimit.Limiter
	if dsn := strings.TrimSpace(cfg.Global.RedisConfig.DSN); dsn != "" {
		limiter, limiterErr := ratelimit.NewRedisLimiter(dsn)
		if limiterErr != nil {
			cfg.Logger.Warn("External Capability Redis limiter unavailable; using bounded process fallback", zap.Error(limiterErr))
		} else {
			externalLimiter = limiter
		}
	}
	verifier := gounoAuth.NewVerifier(cfg.JWKSURL)
	accessService := access.NewService(cfg.DB, access.Bootstrap{
		Issuer: os.Getenv("BLOG_BOOTSTRAP_OWNER_ISSUER"), Subject: os.Getenv("BLOG_BOOTSTRAP_OWNER_SUBJECT"),
	})
	externalRepo := externalrepository.New(cfg.DB)
	externalSvc := externalservice.New(externalRepo, toolRegistry, externalLimiter, cfg.Logger)
	externalManagement := externalservice.NewManagementTransactions(externalSvc, externalRepo, transactor, accessService)
	externalCtrl = externalcontroller.New(externalSvc, externalManagement)
	router.RegisterWebRouterWithOptions(cfg.Engine, router.WebRouterOptions{
		DB: cfg.DB, AuthOptions: cfg.AuthOptions, RedisDSN: cfg.Global.RedisConfig.DSN,
		VisitorSecret: visitorSecret, MediaDir: mediaDir, MediaStore: mediaStore,
		CORSAllowedOrigins: cfg.Global.WebServerConfig.CORSAllowedOrigins,
		PostSvc:            postSvc, PageSvc: pageSvc, MediaSvc: mediaSvc, TaxonomySvc: taxonomySvc, SiteSvc: siteSvc, CommunitySvc: communitySvc,
		AnalyticsSvc: analyticsSvc, RecommendationSvc: recommendationSvc, PostVersionSvc: postVersionSvc, AgentCtrl: agentCtrl, KnowledgeCtrl: knowledgeCtrl, ConnectorCtrl: connectorCtrl, ExternalCtrl: externalCtrl, OperationsCtrl: operationsCtrl, WorkflowCtrl: workflowCtrl, Logger: cfg.Logger, Verifier: verifier,
		AccessService: accessService, SecureCookies: cfg.Global.WebServerConfig.ResolveSecureCookies(cfg.Env),
		BFFClient: bffClient, FeedCallbackURL: os.Getenv("BLOG_OIDC_REDIRECT_URL"),
	})
}

// configureMediaS3Credentials loads optional local-development credentials from
// files, while production accepts S3 static credentials exclusively from
// Docker Secret files. The AWS SDK reads the resulting standard variables.
func configureMediaS3Credentials(env string) error {
	if !strings.EqualFold(strings.TrimSpace(os.Getenv("BLOG_MEDIA_STORAGE")), "s3") {
		return nil
	}
	for _, secret := range [][2]string{
		{"AWS_ACCESS_KEY_ID", "AWS_ACCESS_KEY_ID_FILE"},
		{"AWS_SECRET_ACCESS_KEY", "AWS_SECRET_ACCESS_KEY_FILE"},
	} {
		valueName, fileName := secret[0], secret[1]
		path := strings.TrimSpace(os.Getenv(fileName))
		if env == "production" && strings.TrimSpace(os.Getenv(valueName)) != "" {
			return fmt.Errorf("%s must not be supplied through the environment in production", valueName)
		}
		if env == "production" && path == "" {
			return fmt.Errorf("%s is required when BLOG_MEDIA_STORAGE=s3 in production", fileName)
		}
		if path == "" {
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("read %s: %w", fileName, err)
		}
		value := strings.TrimSpace(string(data))
		if value == "" {
			return fmt.Errorf("%s is empty", fileName)
		}
		if err := os.Setenv(valueName, value); err != nil {
			return fmt.Errorf("set %s: %w", valueName, err)
		}
	}
	return nil
}

func readSecretFromFileOrEnv(filePath, envVal string) string {
	if filePath == "" {
		return envVal
	}
	data, err := os.ReadFile(filePath)
	if err != nil {
		log.Fatalf("read configured secret file %q: %v", filePath, err)
	}
	value := strings.TrimSpace(string(data))
	if value == "" {
		log.Fatalf("configured secret file %q is empty", filePath)
	}
	return value
}

// readOptionalSecretFromFileOrEnv has the same fail-closed file semantics as
// readSecretFromFileOrEnv, but allows an intentionally empty value for optional
// historical encryption keys.
func readOptionalSecretFromFileOrEnv(filePath, envVal string) string {
	if filePath == "" {
		return envVal
	}
	data, err := os.ReadFile(filePath)
	if err != nil {
		log.Fatalf("read configured secret file %q: %v", filePath, err)
	}
	return strings.TrimSpace(string(data))
}

func loadSecretFileIntoEnv(valueName, fileName string) error {
	path := strings.TrimSpace(os.Getenv(fileName))
	if path == "" {
		return nil
	}
	value := readSecretFromFileOrEnv(path, "")
	if value == "" {
		return fmt.Errorf("%s is unreadable or empty", fileName)
	}
	return os.Setenv(valueName, value)
}
