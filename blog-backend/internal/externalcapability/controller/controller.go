package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rushairer/blog-backend/internal/access"
	externaldomain "github.com/rushairer/blog-backend/internal/externalcapability/domain"
	externalservice "github.com/rushairer/blog-backend/internal/externalcapability/service"
	"github.com/rushairer/blog-backend/internal/tool"
	"github.com/rushairer/blog-backend/middleware"
	"github.com/rushairer/gouno"
)

const externalClientContextKey = "external_api_client"

type CapabilityService interface {
	ExternalCatalog() []tool.CatalogItem
	CatalogForClient(*externaldomain.Client) []tool.CatalogItem
	ListClients(context.Context) ([]externaldomain.Client, error)
	ListAudits(context.Context, int64, int) ([]externaldomain.InvocationAudit, error)
	Authenticate(context.Context, string) (*externaldomain.Client, error)
	AllowAuthenticationAttempt(context.Context, string) error
	AllowAuthenticationFailure(context.Context, string) error
	Allow(context.Context, *externaldomain.Client) error
	RecordRateLimited(context.Context, *externaldomain.Client, string, string, string)
	Invoke(context.Context, *externaldomain.Client, string, json.RawMessage, string, string) (json.RawMessage, error)
}

type ManagementService interface {
	CreateClient(context.Context, access.SecurityAudit, string, []string, bool, int, *time.Time) (*externaldomain.CreatedClient, error)
	UpdateClient(context.Context, access.SecurityAudit, int64, string, []string, bool, int, *time.Time) (*externaldomain.Client, error)
	RotateClientKey(context.Context, access.SecurityAudit, int64) (*externaldomain.CreatedClient, error)
	RevokeClient(context.Context, access.SecurityAudit, int64) error
}

type Controller struct {
	service CapabilityService
	management ManagementService
}

func New(service CapabilityService, management ...ManagementService) *Controller {
	var writes ManagementService
	if len(management) > 0 {
		writes = management[0]
	}
	return &Controller{service: service, management: writes}
}

func (ctrl *Controller) managementAudit(c *gin.Context) (access.SecurityAudit, bool) {
	audit, ok := middleware.CurrentSecurityAudit(c)
	if !ok || ctrl.management == nil {
		writeError(c, externalservice.ErrAuditUnavailable)
		return access.SecurityAudit{}, false
	}
	return audit, true
}

// An unacknowledged commit is not proof of rollback. Its success audit may
// already exist, so do not append a contradictory post-handler failure row.
func finishManagement(c *gin.Context, err error) {
	if err == nil || errors.Is(err, externalservice.ErrManagementCommitUncertain) {
		middleware.MarkExternalManagementAuditHandled(c)
	}
}

type createClientRequest struct {
	Name               string     `json:"name"`
	Capabilities       []string   `json:"capabilities"`
	Enabled            *bool      `json:"enabled,omitempty"`
	RateLimitPerMinute int        `json:"rate_limit_per_minute,omitempty"`
	ExpiresAt          *time.Time `json:"expires_at,omitempty"`
}

type updateClientRequest struct {
	Name               string     `json:"name"`
	Capabilities       []string   `json:"capabilities"`
	Enabled            *bool      `json:"enabled"`
	RateLimitPerMinute int        `json:"rate_limit_per_minute,omitempty"`
	ExpiresAt          *time.Time `json:"expires_at,omitempty"`
}

// bindJSON also caps isolated handlers and unknown-length requests.
// Preserve MaxBytesError from a trailing-data Decode so clients receive 413.
func bindJSON(c *gin.Context, value any) error {
	if c.Request.ContentLength > middleware.MaxAPIJSONBody {
		return &http.MaxBytesError{Limit: middleware.MaxAPIJSONBody}
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, middleware.MaxAPIJSONBody)
	decoder := json.NewDecoder(c.Request.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		return err
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		if err != nil {
			return err
		}
		return fmt.Errorf("request body must contain one JSON object")
	}
	return nil
}

// Do not change the established fixed 400 contract for invalid JSON.
// Oversized JSON is a distinct fixed 413; never return decoder details.
func writeRequestBindingError(c *gin.Context, err error) {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		c.JSON(http.StatusRequestEntityTooLarge, gouno.NewErrorResponse(http.StatusRequestEntityTooLarge, "external capability JSON request exceeds 2 MiB"))
		return
	}
	writeError(c, externalservice.ErrInvalid)
}

func parseID(c *gin.Context) (int64, bool) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(c, externalservice.ErrInvalid)
		return 0, false
	}
	return id, true
}

func (ctrl *Controller) ListClients(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	items, err := ctrl.service.ListClients(c.Request.Context())
	if err != nil {
		writeError(c, err)
		return
	}
	c.JSON(http.StatusOK, gouno.NewSuccessResponse(items))
}

func (ctrl *Controller) ListExternalCapabilities(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, gouno.NewSuccessResponse(ctrl.service.ExternalCatalog()))
}

func (ctrl *Controller) ListAudits(c *gin.Context) {
	clientID := int64(0)
	if raw := strings.TrimSpace(c.Query("client_id")); raw != "" {
		parsed, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || parsed <= 0 {
			writeError(c, externalservice.ErrInvalid)
			return
		}
		clientID = parsed
	}
	limit := 100
	if raw := strings.TrimSpace(c.Query("limit")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil {
			writeError(c, externalservice.ErrInvalid)
			return
		}
		limit = parsed
	}
	items, err := ctrl.service.ListAudits(c.Request.Context(), clientID, limit)
	if err != nil {
		writeError(c, err)
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, gouno.NewSuccessResponse(items))
}

func (ctrl *Controller) CreateClient(c *gin.Context) {
	var req createClientRequest
	if err := bindJSON(c, &req); err != nil {
		writeRequestBindingError(c, err)
		return
	}
	audit, ok := ctrl.managementAudit(c)
	if !ok {
		return
	}
	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	created, err := ctrl.management.CreateClient(
		c.Request.Context(), audit, req.Name, req.Capabilities,
		enabled, req.RateLimitPerMinute, req.ExpiresAt,
	)
	finishManagement(c, err)
	if err != nil {
		writeError(c, err)
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusCreated, gouno.NewSuccessResponse(created))
}

func (ctrl *Controller) UpdateClient(c *gin.Context) {
	id, ok := parseID(c)
	if !ok {
		return
	}
	var req updateClientRequest
	if err := bindJSON(c, &req); err != nil {
		writeRequestBindingError(c, err)
		return
	}
	if req.Enabled == nil {
		writeError(c, externalservice.ErrInvalid)
		return
	}
	audit, ok := ctrl.managementAudit(c)
	if !ok {
		return
	}
	item, err := ctrl.management.UpdateClient(
		c.Request.Context(), audit, id, req.Name, req.Capabilities,
		*req.Enabled, req.RateLimitPerMinute, req.ExpiresAt,
	)
	finishManagement(c, err)
	if err != nil {
		writeError(c, err)
		return
	}
	c.JSON(http.StatusOK, gouno.NewSuccessResponse(item))
}

func (ctrl *Controller) RotateClientKey(c *gin.Context) {
	id, ok := parseID(c)
	if !ok {
		return
	}
	audit, ok := ctrl.managementAudit(c)
	if !ok {
		return
	}
	item, err := ctrl.management.RotateClientKey(c.Request.Context(), audit, id)
	finishManagement(c, err)
	if err != nil {
		writeError(c, err)
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, gouno.NewSuccessResponse(item))
}

func (ctrl *Controller) RevokeClient(c *gin.Context) {
	id, ok := parseID(c)
	if !ok {
		return
	}
	audit, ok := ctrl.managementAudit(c)
	if !ok {
		return
	}
	err := ctrl.management.RevokeClient(c.Request.Context(), audit, id)
	finishManagement(c, err)
	if err != nil {
		writeError(c, err)
		return
	}
	c.JSON(http.StatusOK, gouno.NewSuccessResponse(gin.H{"revoked": true}))
}

func (ctrl *Controller) RejectBrowserOrigin() gin.HandlerFunc {
	return func(c *gin.Context) {
		if strings.TrimSpace(c.GetHeader("Origin")) != "" {
			c.JSON(http.StatusForbidden, gouno.NewErrorResponse(http.StatusForbidden, "external API is server-to-server only"))
			c.Abort()
			return
		}
		c.Next()
	}
}

func (ctrl *Controller) Authenticate() gin.HandlerFunc {
	return func(c *gin.Context) {
		header := strings.TrimSpace(c.GetHeader("Authorization"))
		if !strings.HasPrefix(header, "Bearer ") {
			writeError(c, externalservice.ErrUnauthorized)
			c.Abort()
			return
		}
		// Bound database credential lookups before authentication. A denied
		// or uncertain admission never reaches the credential repository.
		if err := ctrl.service.AllowAuthenticationAttempt(c.Request.Context(), c.ClientIP()); err != nil {
			writeError(c, err)
			c.Abort()
			return
		}
		client, err := ctrl.service.Authenticate(
			c.Request.Context(), strings.TrimSpace(strings.TrimPrefix(header, "Bearer ")),
		)
		if err != nil {
			if errors.Is(err, externalservice.ErrUnauthorized) {
				if limitErr := ctrl.service.AllowAuthenticationFailure(
					c.Request.Context(),
					c.ClientIP(),
				); limitErr != nil {
					writeError(c, limitErr)
					c.Abort()
					return
				}
			}
			writeError(c, err)
			c.Abort()
			return
		}
		c.Set(externalClientContextKey, client)
		c.Next()
	}
}

func (ctrl *Controller) RateLimit() gin.HandlerFunc {
	return func(c *gin.Context) {
		client, ok := currentClient(c)
		if !ok {
			writeError(c, externalservice.ErrUnauthorized)
			c.Abort()
			return
		}
		if err := ctrl.service.Allow(c.Request.Context(), client); err != nil {
			if errors.Is(err, externalservice.ErrRateLimited) {
				requestID, _ := c.Get("request_id")
				requestIDText, _ := requestID.(string)
				ctrl.service.RecordRateLimited(
					c.Request.Context(), client, c.Param("name"), requestIDText, c.ClientIP(),
				)
			}
			writeError(c, err)
			c.Abort()
			return
		}
		c.Next()
	}
}

func (ctrl *Controller) Catalog(c *gin.Context) {
	client, ok := currentClient(c)
	if !ok {
		writeError(c, externalservice.ErrUnauthorized)
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, gouno.NewSuccessResponse(ctrl.service.CatalogForClient(client)))
}

func (ctrl *Controller) Invoke(c *gin.Context) {
	client, ok := currentClient(c)
	if !ok {
		writeError(c, externalservice.ErrUnauthorized)
		return
	}
	var req *struct {
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := bindJSON(c, &req); err != nil {
		writeRequestBindingError(c, err)
		return
	}
	// A JSON null decodes successfully into a nil pointer. The external
	// contract requires an object, and explicitly supplied arguments must
	// also be an object. Only omitted arguments retain the service default.
	if req == nil || (len(req.Arguments) != 0 && !strings.HasPrefix(strings.TrimSpace(string(req.Arguments)), "{")) {
		writeError(c, externalservice.ErrInvalid)
		return
	}
	requestID, _ := c.Get("request_id")
	requestIDText, _ := requestID.(string)
	result, err := ctrl.service.Invoke(
		c.Request.Context(), client, c.Param("name"), req.Arguments,
		requestIDText, c.ClientIP(),
	)
	if err != nil {
		writeError(c, err)
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, gouno.NewSuccessResponse(json.RawMessage(result)))
}

func currentClient(c *gin.Context) (*externaldomain.Client, bool) {
	value, ok := c.Get(externalClientContextKey)
	client, valid := value.(*externaldomain.Client)
	return client, ok && valid && client != nil
}

func writeError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, externalservice.ErrManagementCommitUncertain):
		c.Header("Cache-Control", "no-store")
		c.JSON(http.StatusInternalServerError, gouno.NewErrorResponse(http.StatusInternalServerError, "external capability operation outcome unconfirmed; verify state before retrying"))
	case errors.Is(err, externalservice.ErrAuditUnavailable):
		c.JSON(http.StatusInternalServerError, gouno.NewErrorResponse(http.StatusInternalServerError, "external capability operation failed"))
	case errors.Is(err, externalservice.ErrInvalid):
		c.JSON(http.StatusBadRequest, gouno.NewErrorResponse(http.StatusBadRequest, "invalid external capability request"))
	case errors.Is(err, externalservice.ErrUnauthorized):
		c.Header("WWW-Authenticate", "Bearer")
		c.JSON(http.StatusUnauthorized, gouno.NewErrorResponse(http.StatusUnauthorized, "invalid external API key"))
	case errors.Is(err, externalservice.ErrForbidden):
		c.JSON(http.StatusForbidden, gouno.NewErrorResponse(http.StatusForbidden, "external capability is not authorized"))
	case errors.Is(err, externalservice.ErrRateLimited):
		c.Header("Retry-After", "60")
		c.JSON(http.StatusTooManyRequests, gouno.NewErrorResponse(http.StatusTooManyRequests, "external capability rate limit exceeded"))
	case errors.Is(err, externalservice.ErrNotFound):
		c.JSON(http.StatusNotFound, gouno.NewErrorResponse(http.StatusNotFound, "external API client not found"))
	default:
		c.JSON(http.StatusInternalServerError, gouno.NewErrorResponse(http.StatusInternalServerError, "external capability operation failed"))
	}
}
