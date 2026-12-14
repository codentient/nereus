# Spec Delta: web-ui

## REMOVED Requirements

### Requirement: Live model list

## ADDED Requirements

### Requirement: Model list fetch
The model field SHALL offer the models the selected provider lists, fetched
live from that provider with the server's key when scripting is enabled. The
list is fetched in-process by the serving process, is not persisted, and is
re-fetched after a restart; a restart mid-operation leaves runs to the
existing checkpoint and retry behavior. Without scripting the model field
SHALL be a server-rendered text input with example model names, and the form
SHALL remain fully usable.

#### Scenario: Selecting a configured provider shows its models
- **WHEN** the operator selects a provider whose API key is configured, with scripting enabled
- **THEN** the model field presents the models that provider currently lists

#### Scenario: The form works without scripting
- **WHEN** the operator uses the hire form with scripting disabled
- **THEN** the provider choices and a model text input render server-side, and submitting the form succeeds

### Requirement: Model field locked without a list
When the provider's model list is unavailable — missing key, rejected key,
failed fetch, or an empty list — the hire form's scripted model field SHALL
render disabled with a readable note, and submitting without a model SHALL
fail with a readable error and create no agent. On the agent config-edit
form the field SHALL keep the agent's current model editable, so an
unavailable list does not block unrelated edits.

#### Scenario: The hire form locks the model field without a list
- **WHEN** the operator selects a provider whose model list cannot be fetched, with scripting enabled
- **THEN** the model field renders disabled with a readable note, and a submission without a model is rejected with a readable error and no agent appears in the org chart

#### Scenario: The config-edit form keeps the current model
- **WHEN** the operator edits an agent whose provider's model list cannot be fetched
- **THEN** the model field stays enabled holding the agent's current model, and saving the edit succeeds

#### Scenario: A configured key unlocks the field after restart
- **WHEN** the operator configures the provider's key and restarts the server
- **THEN** the model field presents that provider's models again