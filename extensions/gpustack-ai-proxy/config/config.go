// This file is forked from the Higress ai-proxy plugin.
// Upstream: https://github.com/alibaba/higress/blob/36f2f1ac5c7305c5a46c296c617b45d1fbacb7d3/plugins/wasm-go/extensions/ai-proxy/config/config.go
// Forked into gpustack/gpustack-higress-plugins at higress commit 36f2f1ac5c73.
// Local modifications may diverge from upstream; keep this attribution when editing.

package config

import (
	"strings"

	"github.com/gpustack/gpustack-higress-plugins/extensions/gpustack-ai-proxy/provider"
	"github.com/tidwall/gjson"
)

// @Name ai-proxy
// @Category custom
// @Phase UNSPECIFIED_PHASE
// @Priority 0
// @Title zh-CN AI代理
// @Description zh-CN 通过AI助手提供智能对话服务
// @IconUrl https://img.alicdn.com/imgextra/i1/O1CN018iKKih1iVx287RltL_!!6000000004419-2-tps-42-42.png
// @Version 0.1.0
//
// @Contact.name CH3CHO
// @Contact.url https://github.com/CH3CHO
// @Contact.email ch3cho@qq.com
//
// @Example
// { "provider": { "type": "qwen", "apiToken": "YOUR_DASHSCOPE_API_TOKEN", "modelMapping": { "*": "qwen-turbo" } } }
// @End
type PluginConfig struct {
	// @Title zh-CN AI服务提供商配置
	// @Description zh-CN AI服务提供商配置，包含API接口、模型和知识库文件等信息
	providerConfigs []provider.ProviderConfig `required:"true" yaml:"providers"`

	// @Title zh-CN tool/tool_calls 配对校验
	// @Description zh-CN 对 Chat Completions 请求做结构化的 tool/tool_calls 配对校验：off（默认，关闭）、strict（校验失败返回 400）
	toolCallValidation ToolCallValidationMode `yaml:"toolCallValidation"`
	// Set when toolCallValidation fell back to its default because the
	// configured value was unrecognised; logged by the caller of FromJson.
	toolCallValidationWarning string `yaml:"-"`

	// @Title zh-CN 请求优先级来源
	// @Description zh-CN 携带调用方推理请求优先级的请求头（gpustack-ext-auth 写入）：非负整数，越大越紧急，缺失按 0 处理。读取后即从上游请求中移除；是否翻译、如何翻译由各 provider 的 requestPriority（及其 auto 所依据的 engine）决定。
	// Parsed like toolCallValidation: only assigned when the key is present, so
	// a matchRule override inherits the global value; empty means the default.
	requestPrioritySource string `yaml:"requestPrioritySource"`

	activeProviderConfig *provider.ProviderConfig `yaml:"-"`
	activeProvider       provider.Provider        `yaml:"-"`
}

func (c *PluginConfig) FromJson(json gjson.Result) {
	// Parsed before the legacy `provider` branch below, which returns early.
	// Only assigned when the key is present, so a matchRule override that does
	// not mention it inherits the global value copied by parseOverrideRuleConfig.
	if modeJson := json.Get("toolCallValidation"); modeJson.Exists() {
		c.toolCallValidation, c.toolCallValidationWarning = normalizeToolCallValidationMode(modeJson.String())
	}
	if sourceJson := json.Get("requestPrioritySource"); sourceJson.Exists() {
		c.requestPrioritySource = strings.TrimSpace(sourceJson.String())
	}

	if providersJson := json.Get("providers"); providersJson.Exists() && providersJson.IsArray() {
		c.providerConfigs = make([]provider.ProviderConfig, 0)
		for _, providerJson := range providersJson.Array() {
			providerConfig := provider.ProviderConfig{}
			providerConfig.FromJson(providerJson)
			c.providerConfigs = append(c.providerConfigs, providerConfig)
		}
	}

	if providerJson := json.Get("provider"); providerJson.Exists() && providerJson.IsObject() {
		// TODO: For legacy config support. To be removed later.
		providerConfig := provider.ProviderConfig{}
		providerConfig.FromJson(providerJson)
		c.providerConfigs = []provider.ProviderConfig{providerConfig}
		c.activeProviderConfig = &providerConfig
		// Legacy configuration is used and the active provider is determined.
		// We don't need to continue with the new configuration style.
		return
	}

	c.activeProviderConfig = nil

	activeProviderId := json.Get("activeProviderId").String()
	if activeProviderId != "" {
		for _, providerConfig := range c.providerConfigs {
			if providerConfig.GetId() == activeProviderId {
				c.activeProviderConfig = &providerConfig
				break
			}
		}
	}
}

func (c *PluginConfig) Validate() error {
	if c.activeProviderConfig == nil {
		return nil
	}
	if err := c.activeProviderConfig.Validate(); err != nil {
		return err
	}
	return nil
}

func (c *PluginConfig) Complete() error {
	if c.activeProviderConfig == nil {
		c.activeProvider = nil
		return nil
	}

	var err error

	c.activeProvider, err = provider.CreateProvider(*c.activeProviderConfig)
	if err != nil {
		return err
	}

	providerConfig := c.GetProviderConfig()
	return providerConfig.SetApiTokensFailover(c.activeProvider)
}

func (c *PluginConfig) GetProvider() provider.Provider {
	return c.activeProvider
}

// ToolCallValidationWarning returns a non-empty message when the configured
// toolCallValidation value was unrecognised and the default was substituted.
// It is deliberately not an error: see normalizeToolCallValidationMode.
func (c *PluginConfig) ToolCallValidationWarning() string {
	return c.toolCallValidationWarning
}

// GetToolCallValidationMode returns the effective tool/tool_calls pairing mode.
// See ToolCallValidationDefault for why an unset field means off.
func (c *PluginConfig) GetToolCallValidationMode() ToolCallValidationMode {
	if c.toolCallValidation == "" {
		return ToolCallValidationDefault
	}
	return c.toolCallValidation
}

// GetRequestPrioritySource returns the header carrying the caller's request
// priority: the configured one, or the header gpustack-ext-auth writes.
func (c *PluginConfig) GetRequestPrioritySource() string {
	if c.requestPrioritySource == "" {
		return provider.DefaultRequestPrioritySource
	}
	return c.requestPrioritySource
}

// GetRequestPriorityWarning reports an unrecognised requestPriority (or the
// removed requestPriorityTarget key) on the active provider, empty when
// there is nothing to report. Only the active provider is consulted: a
// matchRule selects one, and the others never run, so a typo in an
// unselected entry is not worth a log line per parse.
func (c *PluginConfig) GetRequestPriorityWarning() string {
	if c.activeProviderConfig == nil {
		return ""
	}
	return c.activeProviderConfig.GetRequestPriorityWarning()
}

// GetEngineWarning reports an unrecognised engine on the active provider,
// empty when there is nothing to report. Same scope as
// GetRequestPriorityWarning, for the same reason.
func (c *PluginConfig) GetEngineWarning() string {
	if c.activeProviderConfig == nil {
		return ""
	}
	return c.activeProviderConfig.GetEngineWarning()
}

// GetUpstreamProtocolsWarning reports unrecognised upstreamProtocols entries
// on the active provider, empty when there is nothing to report. Same scope
// as GetRequestPriorityWarning, for the same reason.
func (c *PluginConfig) GetUpstreamProtocolsWarning() string {
	if c.activeProviderConfig == nil {
		return ""
	}
	return c.activeProviderConfig.GetUpstreamProtocolsWarning()
}

func (c *PluginConfig) GetProviderConfig() *provider.ProviderConfig {
	return c.activeProviderConfig
}

// SetActiveProviderForTest replaces the runtime Provider after Complete(); intended for unit tests in package main only.
func (c *PluginConfig) SetActiveProviderForTest(p provider.Provider) {
	c.activeProvider = p
}
