package gateway

import (
	"fmt"
	"strings"
	"time"

	"github.com/luca/llm-protocol-gateway/internal/domain"
)

const providersExportVersion = 1

// ProvidersExportBundle is the JSON shape used by export/import.
type ProvidersExportBundle struct {
	Version         int                     `json:"version"`
	ExportedAt      string                  `json:"exportedAt,omitempty"`
	Providers       []domain.Provider       `json:"providers"`
	CustomProviders []domain.CustomProvider `json:"customProviders,omitempty"`
}

// ProvidersImportResult summarizes an import run.
type ProvidersImportResult struct {
	Created []string `json:"created"`
	Updated []string `json:"updated"`
	Skipped []string `json:"skipped"`
	Errors  []string `json:"errors"`
}

// ExportProviders builds an export bundle for the given provider IDs.
// Empty ids exports all providers. Unknown IDs are reported as errors and skipped.
// OAuth credentials are included as currently stored server-side (full fidelity backup).
func (r *Router) ExportProviders(ids []string) (ProvidersExportBundle, []string) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	bundle := ProvidersExportBundle{
		Version:         providersExportVersion,
		ExportedAt:      time.Now().Format(time.RFC3339),
		Providers:       make([]domain.Provider, 0),
		CustomProviders: make([]domain.CustomProvider, 0),
	}
	var errors []string
	addProvider := func(provider domain.Provider) {
		cloned := cloneProviderForExport(provider)
		bundle.Providers = append(bundle.Providers, cloned)
		if customID := strings.TrimSpace(cloned.CustomProviderID); customID != "" {
			custom, ok := r.customProviderLocked(customID)
			appendCustomProviderExport(&bundle, custom, ok)
		}
	}

	if len(ids) == 0 {
		for _, provider := range r.state.Providers {
			addProvider(provider)
		}
		return bundle, errors
	}

	seen := make(map[string]struct{}, len(ids))
	for _, rawID := range ids {
		id := strings.TrimSpace(rawID)
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		provider, ok := r.providerLocked(id)
		if !ok {
			errors = append(errors, fmt.Sprintf("provider %q not found", id))
			continue
		}
		addProvider(provider)
	}
	return bundle, errors
}

func (r *Router) customProviderLocked(id string) (domain.CustomProvider, bool) {
	for _, provider := range r.state.CustomProviders {
		if strings.TrimSpace(provider.ID) == strings.TrimSpace(id) {
			return cloneCustomProviderForExport(provider), true
		}
	}
	return domain.CustomProvider{}, false
}

func appendCustomProviderExport(bundle *ProvidersExportBundle, provider domain.CustomProvider, ok bool) {
	if !ok || bundle == nil || strings.TrimSpace(provider.ID) == "" {
		return
	}
	for _, existing := range bundle.CustomProviders {
		if existing.ID == provider.ID {
			return
		}
	}
	bundle.CustomProviders = append(bundle.CustomProviders, provider)
}

func cloneCustomProviderForExport(provider domain.CustomProvider) domain.CustomProvider {
	provider = cloneCustomProvider(provider)
	provider.ScriptDir = ""
	provider.Script.UpstreamBaseURL = ""
	return provider
}

// ImportProviders upserts providers from a bundle without deleting unrelated ones.
// Match order: existing id → existing name → create (keeping id when possible).
func (r *Router) ImportProviders(bundle ProvidersExportBundle) ProvidersImportResult {
	result := ProvidersImportResult{
		Created: make([]string, 0),
		Updated: make([]string, 0),
		Skipped: make([]string, 0),
		Errors:  make([]string, 0),
	}

	if bundle.Version != 0 && bundle.Version != providersExportVersion {
		result.Errors = append(result.Errors, fmt.Sprintf("unsupported export version %d (expected %d)", bundle.Version, providersExportVersion))
		return result
	}
	if bundle.Providers == nil {
		result.Errors = append(result.Errors, "providers array is required")
		return result
	}

	for _, custom := range bundle.CustomProviders {
		custom = normalizeCustomProvider(custom)
		if custom.ID == "" || custom.Name == "" {
			result.Errors = append(result.Errors, "custom connector id and name are required")
			continue
		}
		if err := validateCustomProviderDefinition(custom); err != nil {
			result.Errors = append(result.Errors, fmt.Sprintf("custom connector %q: %s", custom.ID, err.Error()))
			continue
		}
		if _, err := r.upsertCustomProviderImport(custom); err != nil {
			result.Errors = append(result.Errors, fmt.Sprintf("custom connector %q: %s", custom.ID, err.Error()))
		}
	}

	for index, incoming := range bundle.Providers {
		label := providerImportLabel(incoming, index)
		normalized, err := prepareProviderForImport(incoming)
		if err != nil {
			result.Errors = append(result.Errors, fmt.Sprintf("%s: %s", label, err.Error()))
			continue
		}

		action, id, err := r.upsertProviderImport(normalized)
		if err != nil {
			result.Errors = append(result.Errors, fmt.Sprintf("%s: %s", label, err.Error()))
			continue
		}
		switch action {
		case "created":
			result.Created = append(result.Created, id)
		case "updated":
			result.Updated = append(result.Updated, id)
		default:
			result.Skipped = append(result.Skipped, id)
		}
	}
	return result
}

func (r *Router) upsertCustomProviderImport(incoming domain.CustomProvider) (domain.CustomProvider, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	incoming = normalizeCustomProvider(incoming)
	if incoming.ID == "" || incoming.Name == "" {
		return domain.CustomProvider{}, fmt.Errorf("custom connector id and name are required")
	}
	for index := range r.state.CustomProviders {
		if r.state.CustomProviders[index].ID == incoming.ID {
			updated := incoming
			updated.CreatedAt = r.state.CustomProviders[index].CreatedAt
			updated.UpdatedAt = nowRFC3339()
			r.state.CustomProviders[index] = updated
			return updated, nil
		}
	}
	for _, existing := range r.state.CustomProviders {
		if strings.EqualFold(existing.Name, incoming.Name) {
			return domain.CustomProvider{}, fmt.Errorf("custom connector name %q already exists", incoming.Name)
		}
	}
	now := nowRFC3339()
	incoming.CreatedAt = now
	incoming.UpdatedAt = now
	r.state.CustomProviders = append(r.state.CustomProviders, incoming)
	return incoming, nil
}

func prepareProviderForImport(provider domain.Provider) (domain.Provider, error) {
	provider.ID = strings.TrimSpace(provider.ID)
	provider.Name = strings.TrimSpace(provider.Name)
	provider.BaseURL = strings.TrimSpace(provider.BaseURL)
	provider.DefaultModel = strings.TrimSpace(provider.DefaultModel)
	provider.DefaultThinkingDepth = strings.TrimSpace(provider.DefaultThinkingDepth)
	provider.APIKeySource = strings.TrimSpace(provider.APIKeySource)
	provider.AuthType = strings.TrimSpace(provider.AuthType)
	provider.AuthHeader = strings.TrimSpace(provider.AuthHeader)
	provider.ExtraEndpoint = strings.TrimSpace(provider.ExtraEndpoint)
	provider.HealthStatus = strings.TrimSpace(provider.HealthStatus)

	if provider.Name == "" {
		return domain.Provider{}, fmt.Errorf("provider name is required")
	}
	if provider.AuthType == "" {
		provider.AuthType = domain.AuthTypeAPIKey
	}
	switch provider.AuthType {
	case domain.AuthTypeAPIKey, domain.AuthTypeClaudeOAuth, domain.AuthTypeCursorOAuth, domain.AuthTypeChatGPTOAuth, domain.AuthTypeQoderPAT, domain.AuthTypeQoderCN,
		domain.AuthTypeWorkBuddy, domain.AuthTypeWorkBuddyAI,
		domain.AuthTypeZCode, domain.AuthTypeZCodeBigModel, domain.AuthTypeTraeCN, domain.AuthTypeTraeGlobal,
		domain.AuthTypeOpenCodeZenFree, domain.AuthTypeSelfRegister:
	default:
		return domain.Provider{}, fmt.Errorf("unsupported authType %q", provider.AuthType)
	}
	if provider.Protocol != "" {
		switch provider.Protocol {
		case domain.ProtocolOpenAIChat, domain.ProtocolOpenAIResponses, domain.ProtocolClaude, domain.ProtocolGemini:
		default:
			return domain.Provider{}, fmt.Errorf("unsupported protocol %q", provider.Protocol)
		}
	}
	if provider.ProviderScript != nil {
		valid := validateProviderScript(*provider.ProviderScript, provider.Protocol)
		if !valid.Valid {
			return domain.Provider{}, fmt.Errorf("invalid providerScript: %s", strings.Join(valid.Errors, "; "))
		}
	}
	if provider.BaseURL == "" &&
		provider.ProviderScript == nil &&
		provider.AuthType != domain.AuthTypeClaudeOAuth &&
		provider.AuthType != domain.AuthTypeCursorOAuth &&
		provider.AuthType != domain.AuthTypeChatGPTOAuth &&
		provider.AuthType != domain.AuthTypeSelfRegister &&
		!isQoderProvider(provider) &&
		!isWorkBuddyAuthType(provider.AuthType) {
		return domain.Provider{}, fmt.Errorf("provider baseUrl is required")
	}

	provider.ClaudeOAuth = sanitizeImportedClaudeOAuth(provider.ClaudeOAuth)
	provider.CursorOAuth = sanitizeImportedCursorOAuth(provider.CursorOAuth)
	provider.ChatGPTOAuth = sanitizeImportedChatGPTOAuth(provider.ChatGPTOAuth)
	provider.QoderPAT = sanitizeImportedQoderPAT(provider.QoderPAT)
	provider.WorkBuddy = sanitizeImportedWorkBuddy(provider.WorkBuddy)
	if provider.RequestAdapter != nil {
		// Drop generated display-only curl; it is rebuilt on read.
		adapter := *provider.RequestAdapter
		adapter.CurlExample = ""
		provider.RequestAdapter = normalizeRequestAdapter(&adapter)
	}
	return provider, nil
}

func sanitizeImportedClaudeOAuth(cred *domain.ClaudeOAuthCredential) *domain.ClaudeOAuthCredential {
	if cred == nil {
		return nil
	}
	access := strings.TrimSpace(cred.AccessToken)
	refresh := strings.TrimSpace(cred.RefreshToken)
	expires := strings.TrimSpace(cred.ExpiresAt)
	scope := strings.TrimSpace(cred.Scope)
	label := strings.TrimSpace(cred.AccountLabel)
	// Redacted client copies only have Connected/metadata — treat as "no secret payload".
	if access == "" && refresh == "" {
		if expires == "" && scope == "" && label == "" && !cred.Connected {
			return nil
		}
		return &domain.ClaudeOAuthCredential{
			ExpiresAt:    expires,
			Scope:        scope,
			AccountLabel: label,
			Connected:    false,
		}
	}
	return &domain.ClaudeOAuthCredential{
		AccessToken:  access,
		RefreshToken: refresh,
		ExpiresAt:    expires,
		Scope:        scope,
		AccountLabel: label,
	}
}

func sanitizeImportedCursorOAuth(cred *domain.CursorOAuthCredential) *domain.CursorOAuthCredential {
	if cred == nil {
		return nil
	}
	access := strings.TrimSpace(cred.AccessToken)
	refresh := strings.TrimSpace(cred.RefreshToken)
	expires := strings.TrimSpace(cred.ExpiresAt)
	label := strings.TrimSpace(cred.AccountLabel)
	if access == "" && refresh == "" {
		if expires == "" && label == "" && !cred.Connected {
			return nil
		}
		return &domain.CursorOAuthCredential{
			ExpiresAt:    expires,
			AccountLabel: label,
			Connected:    false,
		}
	}
	return &domain.CursorOAuthCredential{
		AccessToken:  access,
		RefreshToken: refresh,
		ExpiresAt:    expires,
		AccountLabel: label,
	}
}

func sanitizeImportedWorkBuddy(cred *domain.WorkBuddyCredential) *domain.WorkBuddyCredential {
	if cred == nil {
		return nil
	}
	access := strings.TrimSpace(cred.AccessToken)
	refresh := strings.TrimSpace(cred.RefreshToken)
	expires := strings.TrimSpace(cred.ExpiresAt)
	label := strings.TrimSpace(cred.AccountLabel)
	phone := workBuddyHidablePhone(strings.TrimSpace(cred.Phone))
	userID := strings.TrimSpace(cred.UserID)
	domainName := strings.TrimSpace(cred.Domain)
	if access == "" && refresh == "" {
		if expires == "" && label == "" && phone == "" && userID == "" && !cred.Connected {
			return nil
		}
		return &domain.WorkBuddyCredential{
			ExpiresAt:    expires,
			AccountLabel: label,
			Phone:        phone,
			UserID:       userID,
			Domain:       domainName,
			Connected:    false,
		}
	}
	return &domain.WorkBuddyCredential{
		AccessToken:  access,
		RefreshToken: refresh,
		ExpiresAt:    expires,
		AccountLabel: label,
		Phone:        phone,
		UserID:       userID,
		Domain:       domainName,
		DeviceToken:  strings.TrimSpace(cred.DeviceToken),
	}
}

func sanitizeImportedQoderPAT(cred *domain.QoderCredential) *domain.QoderCredential {
	if cred == nil {
		return nil
	}
	// A Qoder browser sign-in is more than its token pair: the uid and machine id
	// are what its requests are signed with and what a daily check-in is
	// attributed to. The bundle is a full backup, so all of it has to survive the
	// round trip — an import that kept only the tokens restored a card that could
	// neither forward nor be checked in.
	sanitized := *cred
	sanitized.AccessToken = strings.TrimSpace(cred.AccessToken)
	sanitized.RefreshToken = strings.TrimSpace(cred.RefreshToken)
	sanitized.ExpiresAt = strings.TrimSpace(cred.ExpiresAt)
	sanitized.AccountLabel = strings.TrimSpace(cred.AccountLabel)
	sanitized.SignInMode = strings.TrimSpace(cred.SignInMode)
	sanitized.PAT = strings.TrimSpace(cred.PAT)
	sanitized.UID = strings.TrimSpace(cred.UID)
	sanitized.Email = strings.TrimSpace(cred.Email)
	sanitized.Name = strings.TrimSpace(cred.Name)
	sanitized.DeviceToken = strings.TrimSpace(cred.DeviceToken)
	sanitized.DeviceRefresh = strings.TrimSpace(cred.DeviceRefresh)
	sanitized.MachineID = strings.TrimSpace(cred.MachineID)
	// HasStoredToken is computed when a provider is redacted for the browser,
	// never carried: an import must not be able to assert it.
	sanitized.HasStoredToken = false
	if sanitized.AccessToken == "" && sanitized.RefreshToken == "" && sanitized.DeviceToken == "" {
		if sanitized.ExpiresAt == "" && sanitized.AccountLabel == "" && sanitized.UID == "" && !cred.Connected {
			return nil
		}
		// A metadata-only bundle (an export taken without credentials) says
		// nothing about a live sign-in.
		sanitized.Connected = false
	}
	return &sanitized
}

func sanitizeImportedChatGPTOAuth(cred *domain.ChatGPTOAuthCredential) *domain.ChatGPTOAuthCredential {
	if cred == nil {
		return nil
	}
	access := strings.TrimSpace(cred.AccessToken)
	refresh := strings.TrimSpace(cred.RefreshToken)
	expires := strings.TrimSpace(cred.ExpiresAt)
	accountID := strings.TrimSpace(cred.ChatGPTAccountID)
	label := strings.TrimSpace(cred.AccountLabel)
	if access == "" && refresh == "" {
		if expires == "" && accountID == "" && label == "" && !cred.Connected {
			return nil
		}
		return &domain.ChatGPTOAuthCredential{
			ExpiresAt:    expires,
			AccountLabel: label,
			Connected:    false,
		}
	}
	return &domain.ChatGPTOAuthCredential{
		AccessToken:      access,
		RefreshToken:     refresh,
		ExpiresAt:        expires,
		ChatGPTAccountID: accountID,
		AccountLabel:     label,
	}
}

func (r *Router) upsertProviderImport(incoming domain.Provider) (action string, id string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	targetIndex := -1
	if incoming.ID != "" {
		for index := range r.state.Providers {
			if r.state.Providers[index].ID == incoming.ID {
				targetIndex = index
				break
			}
		}
	}
	if targetIndex < 0 {
		for index := range r.state.Providers {
			if strings.EqualFold(r.state.Providers[index].Name, incoming.Name) {
				targetIndex = index
				break
			}
		}
	}

	if targetIndex >= 0 {
		updated := mergeProviderImport(r.state.Providers[targetIndex], incoming)
		normalizeProvider(&updated)
		if updated.ProviderScript != nil {
			// 导出包里的 baseUrl 是本机旧端口；导入到另一台机器后必须按新
			// Provider ID 重新派生脚本端口，否则会指向别人的配置或空端口。
			updated.BaseURL = providerScriptRuntimes.apiBaseURL(updated)
		}
		r.state.Providers[targetIndex] = updated
		r.rebuildModelsLocked()
		return "updated", updated.ID, nil
	}

	created := incoming
	if created.ID == "" {
		created.ID = uniqueID(slug(created.Name), func(id string) bool {
			for _, item := range r.state.Providers {
				if item.ID == id {
					return true
				}
			}
			return false
		})
	} else {
		for _, item := range r.state.Providers {
			if item.ID == created.ID {
				return "", "", fmt.Errorf("provider id %q already exists", created.ID)
			}
		}
	}
	normalizeProvider(&created)
	if created.ProviderScript != nil {
		created.BaseURL = providerScriptRuntimes.apiBaseURL(created)
	}
	r.state.Providers = append(r.state.Providers, created)
	r.rebuildModelsLocked()
	return "created", created.ID, nil
}

func mergeProviderImport(existing, incoming domain.Provider) domain.Provider {
	updated := existing
	updated.Name = incoming.Name
	if incoming.Protocol != "" {
		updated.Protocol = incoming.Protocol
	}
	updated.BaseURL = incoming.BaseURL
	updated.APIKeySource = incoming.APIKeySource
	updated.DefaultModel = incoming.DefaultModel
	updated.DefaultThinkingDepth = incoming.DefaultThinkingDepth
	if incoming.AuthHeader != "" {
		updated.AuthHeader = incoming.AuthHeader
	}
	updated.ExtraEndpoint = incoming.ExtraEndpoint
	if incoming.AuthType != "" {
		updated.AuthType = incoming.AuthType
	}
	if incoming.HealthStatus != "" {
		updated.HealthStatus = incoming.HealthStatus
	}
	if incoming.Models != nil {
		// 导入包自己带了窗口设置，就以它为谁；没带的（升级前导出的包）沿用本机
		// 已有的那份，别让一次恢复把运维手动设的窗口悄悄抹掉。
		updated.Models = carryModelRoutingOverrides(cloneModels(incoming.Models), existing.Models)
	}
	updated.RequestAdapter = cloneRequestAdapter(incoming.RequestAdapter)
	if incoming.ProtocolEndpoints != nil {
		updated.ProtocolEndpoints = normalizeProtocolEndpointsMap(incoming.ProtocolEndpoints)
	}
	updated.ProviderScript = cloneProviderScript(incoming.ProviderScript)
	updated.CustomProviderID = incoming.CustomProviderID
	updated.ClaudeOAuth = mergeClaudeOAuthImport(existing.ClaudeOAuth, incoming.ClaudeOAuth)
	updated.CursorOAuth = mergeCursorOAuthImport(existing.CursorOAuth, incoming.CursorOAuth)
	updated.ChatGPTOAuth = mergeChatGPTOAuthImport(existing.ChatGPTOAuth, incoming.ChatGPTOAuth)
	updated.QoderPAT = mergeQoderPATImport(existing.QoderPAT, incoming.QoderPAT)
	updated.WorkBuddy = mergeWorkBuddyImport(existing.WorkBuddy, incoming.WorkBuddy)
	return updated
}

// cloneProviderScript 复制脚本配置，避免应用导入包里的指针后被后续修改
// 反向污染调用方持有的对象。脚本正文和依赖都按值保存。
func cloneProviderScript(script *domain.ProviderScript) *domain.ProviderScript {
	if script == nil {
		return nil
	}
	copy := *script
	return &copy
}

func mergeWorkBuddyImport(existing, incoming *domain.WorkBuddyCredential) *domain.WorkBuddyCredential {
	if incoming == nil {
		return cloneWorkBuddy(existing)
	}
	if strings.TrimSpace(incoming.AccessToken) != "" || strings.TrimSpace(incoming.RefreshToken) != "" {
		return cloneWorkBuddy(incoming)
	}
	if existing == nil {
		return nil
	}
	merged := *existing
	if incoming.Phone != "" {
		merged.Phone = incoming.Phone
	}
	if incoming.AccountLabel != "" {
		merged.AccountLabel = incoming.AccountLabel
	}
	if incoming.UserID != "" {
		merged.UserID = incoming.UserID
	}
	if incoming.Domain != "" {
		merged.Domain = incoming.Domain
	}
	return cloneWorkBuddy(&merged)
}

func cloneWorkBuddy(cred *domain.WorkBuddyCredential) *domain.WorkBuddyCredential {
	if cred == nil {
		return nil
	}
	cloned := *cred
	return &cloned
}

func mergeQoderPATImport(existing, incoming *domain.QoderCredential) *domain.QoderCredential {
	if incoming == nil {
		return cloneQoderPAT(existing)
	}
	if strings.TrimSpace(incoming.AccessToken) != "" || strings.TrimSpace(incoming.RefreshToken) != "" ||
		strings.TrimSpace(incoming.DeviceToken) != "" {
		return cloneQoderPAT(incoming)
	}
	if existing == nil {
		return nil
	}
	merged := *existing
	if incoming.ExpiresAt != "" {
		merged.ExpiresAt = incoming.ExpiresAt
	}
	if incoming.AccountLabel != "" {
		merged.AccountLabel = incoming.AccountLabel
	}
	// Identity the live account never learned — a card signed in before the
	// account endpoints were asked — is worth taking from the bundle, since the
	// bundle's copy came from a machine that did know it.
	if merged.UID == "" {
		merged.UID = incoming.UID
	}
	if merged.Email == "" {
		merged.Email = incoming.Email
	}
	if merged.Name == "" {
		merged.Name = incoming.Name
	}
	if merged.MachineID == "" {
		merged.MachineID = incoming.MachineID
	}
	return &merged
}

func mergeClaudeOAuthImport(existing, incoming *domain.ClaudeOAuthCredential) *domain.ClaudeOAuthCredential {
	if incoming == nil {
		return cloneClaudeOAuth(existing)
	}
	if strings.TrimSpace(incoming.AccessToken) != "" || strings.TrimSpace(incoming.RefreshToken) != "" {
		return cloneClaudeOAuth(incoming)
	}
	// Metadata-only import: keep existing secrets, refresh non-secret fields when present.
	if existing == nil {
		return nil
	}
	merged := *existing
	if incoming.ExpiresAt != "" {
		merged.ExpiresAt = incoming.ExpiresAt
	}
	if incoming.Scope != "" {
		merged.Scope = incoming.Scope
	}
	if incoming.AccountLabel != "" {
		merged.AccountLabel = incoming.AccountLabel
	}
	return &merged
}

func mergeCursorOAuthImport(existing, incoming *domain.CursorOAuthCredential) *domain.CursorOAuthCredential {
	if incoming == nil {
		return cloneCursorOAuth(existing)
	}
	if strings.TrimSpace(incoming.AccessToken) != "" || strings.TrimSpace(incoming.RefreshToken) != "" {
		return cloneCursorOAuth(incoming)
	}
	if existing == nil {
		return nil
	}
	merged := *existing
	if incoming.ExpiresAt != "" {
		merged.ExpiresAt = incoming.ExpiresAt
	}
	if incoming.AccountLabel != "" {
		merged.AccountLabel = incoming.AccountLabel
	}
	return &merged
}

func mergeChatGPTOAuthImport(existing, incoming *domain.ChatGPTOAuthCredential) *domain.ChatGPTOAuthCredential {
	if incoming == nil {
		return cloneChatGPTOAuth(existing)
	}
	if strings.TrimSpace(incoming.AccessToken) != "" || strings.TrimSpace(incoming.RefreshToken) != "" {
		return cloneChatGPTOAuth(incoming)
	}
	if existing == nil {
		return nil
	}
	merged := *existing
	if incoming.ExpiresAt != "" {
		merged.ExpiresAt = incoming.ExpiresAt
	}
	if incoming.AccountLabel != "" {
		merged.AccountLabel = incoming.AccountLabel
	}
	if merged.ChatGPTAccountID == "" {
		merged.ChatGPTAccountID = incoming.ChatGPTAccountID
	}
	return &merged
}

func cloneChatGPTOAuth(cred *domain.ChatGPTOAuthCredential) *domain.ChatGPTOAuthCredential {
	if cred == nil {
		return nil
	}
	cloned := *cred
	return &cloned
}
func cloneProviderForExport(provider domain.Provider) domain.Provider {
	cloned := provider
	cloned.Models = cloneModels(provider.Models)
	cloned.RequestAdapter = cloneRequestAdapter(provider.RequestAdapter)
	if provider.ProviderScript != nil {
		copy := *provider.ProviderScript
		cloned.ProviderScript = &copy
	}
	cloned.ClaudeOAuth = cloneClaudeOAuth(provider.ClaudeOAuth)
	cloned.CursorOAuth = cloneCursorOAuth(provider.CursorOAuth)
	cloned.QoderPAT = cloneQoderPAT(provider.QoderPAT)
	cloned.WorkBuddy = cloneWorkBuddy(provider.WorkBuddy)
	if cloned.WorkBuddy != nil {
		cloned.WorkBuddy.Phone = workBuddyHidablePhone(cloned.WorkBuddy.Phone)
	}
	if cloned.RequestAdapter != nil {
		cloned.RequestAdapter.CurlExample = ""
	}
	return cloned
}

func cloneModels(models []domain.Model) []domain.Model {
	if models == nil {
		return nil
	}
	out := make([]domain.Model, len(models))
	copy(out, models)
	return out
}

func cloneRequestAdapter(adapter *domain.RequestAdapter) *domain.RequestAdapter {
	if adapter == nil {
		return nil
	}
	cloned := *adapter
	if adapter.Headers != nil {
		cloned.Headers = make(map[string]string, len(adapter.Headers))
		for key, value := range adapter.Headers {
			cloned.Headers[key] = value
		}
	}
	if adapter.ModelMapping != nil {
		cloned.ModelMapping = make(map[string]string, len(adapter.ModelMapping))
		for key, value := range adapter.ModelMapping {
			cloned.ModelMapping[key] = value
		}
	}
	return &cloned
}

func cloneClaudeOAuth(cred *domain.ClaudeOAuthCredential) *domain.ClaudeOAuthCredential {
	if cred == nil {
		return nil
	}
	cloned := *cred
	return &cloned
}

func cloneCursorOAuth(cred *domain.CursorOAuthCredential) *domain.CursorOAuthCredential {
	if cred == nil {
		return nil
	}
	cloned := *cred
	return &cloned
}

func cloneQoderPAT(cred *domain.QoderCredential) *domain.QoderCredential {
	if cred == nil {
		return nil
	}
	cloned := *cred
	return &cloned
}

func providerImportLabel(provider domain.Provider, index int) string {
	if strings.TrimSpace(provider.ID) != "" {
		return provider.ID
	}
	if strings.TrimSpace(provider.Name) != "" {
		return provider.Name
	}
	return fmt.Sprintf("providers[%d]", index)
}

// ParseProviderExportIDs splits a comma-separated ids query value.
func ParseProviderExportIDs(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	ids := make([]string, 0, len(parts))
	for _, part := range parts {
		id := strings.TrimSpace(part)
		if id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}
