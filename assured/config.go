package assured

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"time"

	"github.com/open-ships/teleop"
	"github.com/open-ships/teleop/audit"
	"github.com/open-ships/teleop/safety"
)

// prepareConfig validates the caller's configuration and then crosses its two
// open-ended JSON boundaries exactly once. The returned configuration contains
// only frozen safe-state bytes and JSON-native provenance, so the Recorder and
// Authority cannot observe different results from a stateful Marshaler.
func prepareConfig(config Config) (Config, error) {
	// Resolve the compatibility spelling once, before validation or callbacks.
	// Reject dual configuration even when equal: no precedence or field merging
	// may silently change the interlocks that are validated and recorded.
	if config.Maritime != (safety.StrictConfig{}) {
		if config.Safety != (safety.StrictConfig{}) {
			return Config{}, fmt.Errorf("%w: set either Safety or Maritime, not both", ErrInvalidConfig)
		}
		config.Safety = config.Maritime
		config.Maritime = safety.StrictConfig{}
	}
	if err := validateConfig(config); err != nil {
		return Config{}, err
	}
	if _, exists := config.Provenance.Config[ProvenanceConfigKey]; exists {
		return Config{}, fmt.Errorf(
			"%w: provenance config key %q is reserved",
			ErrInvalidConfig,
			ProvenanceConfigKey,
		)
	}

	safePayload, err := normalizeConfigurationJSON(
		"engineered safe-state payload",
		config.Authority.EngineeredSafeState.Payload,
	)
	if err != nil {
		return Config{}, err
	}
	// A typed nil RawMessage inside any would be re-encoded as explicit null.
	if safePayload != nil {
		config.Authority.EngineeredSafeState.Payload = safePayload
	}

	provenance, err := normalizeProvenance(config.Provenance)
	if err != nil {
		return Config{}, err
	}
	checkpointEvery := config.CheckpointEvery
	if checkpointEvery == 0 {
		checkpointEvery = audit.DefaultCheckpointEvery
	}
	config.CheckpointEvery = checkpointEvery
	config.Processors = slices.Clone(config.Processors)
	processorTypes := make([]string, len(config.Processors))
	for i, processor := range config.Processors {
		processorTypes[i] = reflect.TypeOf(processor).String()
	}

	// Keep a separate slice in provenance even though both copies contain the
	// same normalized bytes. Neither subsystem can mutate the other's payload.
	provenanceSafePayload := append(json.RawMessage(nil), safePayload...)
	provenance.Config[ProvenanceConfigKey] = assuredProvenanceProfile{
		Processors: processorTypes,
		Maritime: assuredSafetyProfile{
			CommandTimeout:      config.Safety.CommandTimeout,
			TransportTimeout:    config.Safety.TransportTimeout,
			DeadMan:             config.Safety.DeadMan,
			DeadManReactuation:  config.Safety.DeadManReactuation,
			LoopWatchdog:        config.Safety.LoopWatchdog,
			ArmStickTolerance:   config.Safety.ArmStickTolerance,
			ArmTriggerTolerance: config.Safety.ArmTriggerTolerance,
		},
		Authority: assuredAuthorityProfile{
			PolicyType: reflect.TypeOf(config.Authority.Policy).String(),
			EngineeredSafeState: assuredSafeCommand{
				Name:    config.Authority.EngineeredSafeState.Name,
				Payload: provenanceSafePayload,
			},
			CommandTTL:                   config.Authority.CommandTTL,
			RequireAppliedAcknowledgment: config.Authority.RequireAppliedAcknowledgment,
			ClockSource:                  "system",
		},
		Evidence: assuredEvidenceProfile{
			FlushEveryEvent:     true,
			SynchronousAudit:    true,
			PipelineAttestation: true,
			RequiredWitness:     true,
			CheckpointInterval:  config.CheckpointInterval,
			CheckpointEvery:     checkpointEvery,
			WitnessTimeout:      config.WitnessTimeout,
			ShutdownTimeout:     config.ShutdownTimeout,
			LivenessInterval:    assuredLivenessInterval(config.Safety),
		},
	}
	config.Provenance = provenance
	return config, nil
}

func assuredLivenessInterval(config safety.StrictConfig) time.Duration {
	return max(config.TransportTimeout/2, time.Nanosecond)
}

func normalizeConfigurationJSON(label string, value any) (encoded json.RawMessage, err error) {
	if value == nil {
		return nil, nil
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			encoded = nil
			err = errors.Join(
				ErrInvalidConfig,
				teleop.ErrCallbackPanic,
				fmt.Errorf("%s JSON callback: %v", label, recovered),
			)
		}
	}()
	payload, marshalErr := json.Marshal(value)
	if marshalErr != nil {
		return nil, errors.Join(
			ErrInvalidConfig,
			fmt.Errorf("%s: %w", label, marshalErr),
		)
	}
	return append(json.RawMessage(nil), payload...), nil
}

func normalizeProvenance(provenance audit.Provenance) (normalized audit.Provenance, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			normalized = audit.Provenance{}
			err = errors.Join(
				ErrInvalidConfig,
				teleop.ErrCallbackPanic,
				fmt.Errorf("provenance JSON callback: %v", recovered),
			)
		}
	}()
	encoded, marshalErr := json.Marshal(provenance)
	if marshalErr != nil {
		return audit.Provenance{}, errors.Join(
			ErrInvalidConfig,
			fmt.Errorf("provenance: %w", marshalErr),
		)
	}
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.UseNumber()
	decoder.DisallowUnknownFields()
	if decodeErr := decoder.Decode(&normalized); decodeErr != nil {
		return audit.Provenance{}, errors.Join(
			ErrInvalidConfig,
			fmt.Errorf("normalize provenance: %w", decodeErr),
		)
	}
	return normalized, nil
}

func validateConfig(config Config) (result error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			result = errors.Join(
				result,
				ErrInvalidConfig,
				fmt.Errorf("%w: configuration callback: %v", teleop.ErrCallbackPanic, recovered),
			)
		}
	}()
	if config.EvidenceStore == nil || nilInterface(config.EvidenceStore) {
		result = errors.Join(result, fmt.Errorf("%w: EvidenceStore is required", ErrInvalidConfig))
	}
	if config.Signer == nil || nilInterface(config.Signer) {
		result = errors.Join(result, fmt.Errorf("%w: Signer is required", ErrInvalidConfig))
	} else if key, err := signerPublicKey(config.Signer); err != nil {
		result = errors.Join(result, fmt.Errorf("%w: Signer: %w", ErrInvalidConfig, err))
	} else if len(key) != ed25519.PublicKeySize {
		result = errors.Join(result, fmt.Errorf(
			"%w: Signer must expose an Ed25519 public key",
			ErrInvalidConfig,
		))
	}
	if config.Anchor == nil || nilInterface(config.Anchor) {
		result = errors.Join(result, fmt.Errorf("%w: external Anchor is required", ErrInvalidConfig))
	}
	if config.Actuator == nil || nilInterface(config.Actuator) {
		result = errors.Join(result, fmt.Errorf("%w: Actuator is required", ErrInvalidConfig))
	}
	if config.Authority.Policy == nil || nilInterface(config.Authority.Policy) {
		result = errors.Join(result, fmt.Errorf("%w: Authority.Policy is required", ErrInvalidConfig))
	}
	for i, processor := range config.Processors {
		value := reflect.ValueOf(processor)
		if !value.IsValid() || value.Kind() != reflect.Pointer || value.IsNil() {
			result = errors.Join(result, fmt.Errorf("%w: processor %d must be a non-nil pointer instance", ErrInvalidConfig, i))
		}
	}
	if err := validateProvenance(config.Provenance); err != nil {
		result = errors.Join(result, err)
	}
	if config.CheckpointInterval <= 0 {
		result = errors.Join(result, fmt.Errorf("%w: CheckpointInterval must be positive", ErrInvalidConfig))
	}
	if config.WitnessTimeout <= 0 {
		result = errors.Join(result, fmt.Errorf("%w: WitnessTimeout must be positive", ErrInvalidConfig))
	}
	if config.ShutdownTimeout <= 0 {
		result = errors.Join(result, fmt.Errorf("%w: ShutdownTimeout must be positive", ErrInvalidConfig))
	}
	if config.Authority.CommandTTL <= 0 {
		result = errors.Join(result, fmt.Errorf("%w: command TTL must be positive", ErrInvalidConfig))
	}
	if config.Authority.EngineeredSafeState.Name == "" {
		result = errors.Join(result, fmt.Errorf(
			"%w: engineered safe-state command name is required",
			ErrInvalidConfig,
		))
	}
	if !config.Authority.RequireAppliedAcknowledgment {
		result = errors.Join(result, fmt.Errorf(
			"%w: Authority.RequireAppliedAcknowledgment must be enabled",
			ErrInvalidConfig,
		))
	}
	if config.Authority.Now != nil {
		result = errors.Join(result, fmt.Errorf(
			"%w: Authority.Now must be nil; Assured requires the system clock",
			ErrInvalidConfig,
		))
	}
	for _, deadline := range []struct {
		name  string
		value time.Duration
	}{
		{name: "command timeout", value: config.Safety.CommandTimeout},
		{name: "transport timeout", value: config.Safety.TransportTimeout},
		{name: "loop watchdog", value: config.Safety.LoopWatchdog},
		{name: "dead-man re-actuation", value: config.Safety.DeadManReactuation},
		{name: "shutdown timeout", value: config.ShutdownTimeout},
	} {
		if deadline.value > 0 && config.Authority.CommandTTL > deadline.value {
			result = errors.Join(result, fmt.Errorf(
				"%w: command TTL %s exceeds %s %s",
				ErrInvalidConfig,
				config.Authority.CommandTTL,
				deadline.name,
				deadline.value,
			))
		}
	}
	if _, err := safety.NewStrict(config.Safety); err != nil {
		result = errors.Join(result, ErrInvalidConfig, err)
	}
	return result
}

func validateProvenance(provenance audit.Provenance) error {
	var missing []string
	for _, field := range []struct {
		name  string
		value string
	}{
		{name: "application", value: provenance.Application},
		{name: "application_version", value: provenance.ApplicationVersion},
		{name: "operator", value: provenance.Operator},
		{name: "authorization", value: provenance.Authorization},
	} {
		if field.value == "" {
			missing = append(missing, field.name)
		}
	}
	if len(provenance.Config) == 0 {
		missing = append(missing, "config")
	}
	if len(missing) > 0 {
		return fmt.Errorf("%w: incomplete provenance fields %v", ErrInvalidConfig, missing)
	}
	return nil
}
