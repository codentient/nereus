# Spec Delta

## ADDED Requirements

### Requirement: Provider choice with credential status
The agent hire form and the agent config-edit form SHALL present the provider
as a choice among the providers the system supports: gemini, openai, and
anthropic. Each option SHALL be labeled to say whether that provider's API key
is configured on this server. A provider whose key is not configured SHALL
remain selectable, and the form SHALL make visible that runs using it will fail
until the key is set.

#### Scenario: The hire form lists the supported providers
- **WHEN** the operator opens the hire form
- **THEN** the provider field offers gemini, openai, and anthropic, each marked according to whether its API key is configured on this server

#### Scenario: An unconfigured provider stays selectable
- **WHEN** the operator opens the hire form on a server with no OpenAI API key configured
- **THEN** openai remains among the choices, marked as lacking a key, and the form states that runs using it will fail until the key is set

### Requirement: Live model list
The model field SHALL offer the models the selected provider lists, fetched
live from that provider with the server's key when scripting is enabled. When
the fetch fails or the key is missing, it SHALL degrade readably to a text
input with example model names. Without scripting it SHALL be a
server-rendered text input with examples, and the form SHALL remain fully
usable. The list is fetched in-process by the serving process, is not
persisted, and is re-fetched after a restart.

#### Scenario: Selecting a configured provider shows its models
- **WHEN** the operator selects a provider whose API key is configured, with scripting enabled
- **THEN** the model field presents the models that provider currently lists

#### Scenario: A failed fetch degrades to manual entry
- **WHEN** the selected provider's model list cannot be fetched within its timeout
- **THEN** the model field falls back to a text input with example model names and a readable note, and the operator can still complete the hire or config edit

#### Scenario: The form works without scripting
- **WHEN** the operator uses the hire form with scripting disabled
- **THEN** the provider choices and a model text input render server-side, and submitting the form succeeds

### Requirement: Unsupported provider rejected
Submitting the hire or config-edit form with a provider outside the supported
set SHALL fail with a readable error, the form SHALL re-render with the
submitted values preserved, and no agent SHALL be created or changed.

#### Scenario: A made-up provider is rejected
- **WHEN** a hire request names a provider the system does not support
- **THEN** the hire is rejected with a readable error, no agent appears in the org chart, and the form re-renders with the submitted values