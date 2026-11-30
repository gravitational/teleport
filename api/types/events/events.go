/*
Copyright 2022 Gravitational, Inc.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package events

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	"github.com/gogo/protobuf/types"
	"github.com/gravitational/trace"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	auditlogpb "github.com/gravitational/teleport/api/gen/proto/go/teleport/auditlog/v1"
	"github.com/gravitational/teleport/api/types/wrappers"
	"github.com/gravitational/teleport/api/utils"
)

// ToUnstructured converts the event stored in the AuditEvent interface
// to unstructured.
// If the event is a session print event, it is converted to a plugins printEvent struct
// which is then converted to structpb.Struct. Otherwise the event is marshaled directly.
func ToUnstructured(evt AuditEvent) (*auditlogpb.EventUnstructured, error) {
	payload, err := json.Marshal(evt)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	id := computeEventID(evt, payload)

	str := &structpb.Struct{}
	if err := str.UnmarshalJSON(payload); err != nil {
		return nil, trace.Wrap(err)
	}

	// If the event is a session print event, convert it to a printEvent struct
	// to include the `data` field in the JSON.
	if p, ok := evt.(*SessionPrint); ok {
		const printEventDataKey = "data"
		// append the `data` field to the unstructured event
		str.Fields[printEventDataKey], err = structpb.NewValue(p.Data)
		if err != nil {
			return nil, trace.Wrap(err)
		}
	}

	return &auditlogpb.EventUnstructured{
		Type:         evt.GetType(),
		Index:        evt.GetIndex(),
		Time:         timestamppb.New(evt.GetTime()),
		Id:           id,
		Unstructured: str,
	}, nil
}

// computeEventID computes the ID of the event. If the event already has an ID, it is returned.
// Otherwise, the event is marshaled to JSON and the SHA256 hash of the JSON is returned.
func computeEventID(evt AuditEvent, payload []byte) string {
	id := evt.GetID()
	if id != "" {
		return id
	}

	hash := sha256.Sum256(payload)
	return hex.EncodeToString(hash[:])
}

// trimStr trims a string to a given length.
func trimStr[T string | []byte](s T, n int) T {
	// Starting at 2 to leave room for quotes at the begging and end.
	charCount := 2
	for i := range len(s) {
		// Make sure we always have room to add an escape character if necessary.
		if charCount+1 > n {
			return s[:i]
		}
		r := rune(s[i])
		if r == '"' || r == '\\' {
			charCount++
		}
		charCount++
	}
	return s
}

// maxSizePerField returns the maximum size each field can be when trimming.
func maxSizePerField(maxSize, customFields int) int {
	if customFields == 0 {
		return maxSize
	}
	return maxSize / customFields
}

// adjustedMaxSize returns the maximum size to trim an event to after
// accounting for the size of the message without custom fields that
// will be trimmed.
func adjustedMaxSize(e AuditEvent, maxSize int) int {
	// Use 10% max size ballast + message size without custom fields.
	sizeBallast := maxSize/10 + e.Size()
	return maxSize - sizeBallast
}

// nonEmptyStr returns 1 if the input string is not empty
func nonEmptyStr[T string | []byte](s T) int {
	if len(s) == 0 {
		return 0
	}
	return 1
}

// nonEmptyStrs returns the number of non-empty strings.
func nonEmptyStrs(s ...string) int {
	nonEmptyStrs := 0
	for _, s := range s {
		if s != "" {
			nonEmptyStrs++
		}
	}
	return nonEmptyStrs
}

// nonEmptyStrsInSlice returns the number of non-empty elements in a
// slice of strings.
func nonEmptyStrsInSlice[T ~string](s ...[]T) int {
	nonEmptyStrs := 0
	for _, s := range s {
		if len(s) != 0 {
			nonEmptyStrs += len(s)
		}
	}
	return nonEmptyStrs
}

// trimStrSlice trims each element in a slice of strings to a given
// length.
func trimStrSlice[T ~string](strs []T, maxSize int) []T {
	if len(strs) == 0 {
		return nil
	}
	trimmed := make([]T, len(strs))
	for i, v := range strs {
		trimmed[i] = T(trimStr(string(v), maxSize))
	}
	return trimmed
}

func (m *Status) nonEmptyStrs() int {
	return nonEmptyStrs(m.Error, m.UserMessage)
}

func (m *Status) trimToMaxFieldSize(maxFieldSize int) Status {
	out := *m
	out.Error = trimStr(m.Error, maxFieldSize)
	out.UserMessage = trimStr(m.UserMessage, maxFieldSize)
	return out
}

func (m *Struct) nonEmptyStrs() int {
	if m == nil {
		return 0
	}
	var toTrim int
	for _, v := range m.Fields {
		toTrim++

		if v != nil {
			if v.GetStringValue() != "" {
				toTrim++
				continue
			}
			if l := v.GetListValue(); l != nil {
				for _, lv := range l.Values {
					if lv.GetStringValue() != "" {
						toTrim++
					}
				}
			}
		}
	}

	return toTrim
}

func (m *Struct) trimToMaxFieldSize(maxFieldSize int) *Struct {
	if m == nil || len(m.Fields) == 0 {
		return m
	}

	out := Struct{
		Struct: types.Struct{
			Fields: make(map[string]*types.Value),
		},
	}
	for k, v := range m.Fields {
		trimmedKey := trimStr(k, maxFieldSize)

		if v != nil {
			if strVal := v.GetStringValue(); strVal != "" {
				trimmedVal := trimStr(strVal, maxFieldSize)
				out.Fields[trimmedKey] = &types.Value{
					Kind: &types.Value_StringValue{
						StringValue: trimmedVal,
					},
				}
			} else if l := v.GetListValue(); l != nil {
				for i, lv := range l.Values {
					if strVal := lv.GetStringValue(); strVal != "" {
						trimmedVal := trimStr(strVal, maxFieldSize)
						l.Values[i] = &types.Value{
							Kind: &types.Value_StringValue{
								StringValue: trimmedVal,
							},
						}
					}
				}
			}
		}
	}
	return &out
}

func (m *CommandMetadata) nonEmptyStrs() int {
	return nonEmptyStrs(m.Command, m.Error)
}

func (m *CommandMetadata) trimToMaxSize(maxSize int) CommandMetadata {
	var out CommandMetadata
	out.Command = trimStr(m.Command, maxSize)
	out.Error = trimStr(m.Error, maxSize)
	return out
}

// nonEmptyStrsInMap returns the number of non-empty keys and values in
// a map of strings to strings.
func nonEmptyStrsInMap(m map[string]string) int {
	var toTrim int
	for k, v := range m {
		if k != "" {
			toTrim++
		}
		if v != "" {
			toTrim++
		}
	}
	return toTrim
}

// trimMap trims each key and value in a map of strings to strings
// to a given length.
func trimMap(m map[string]string, maxSize int) map[string]string {
	for k, v := range m {
		delete(m, k)
		trimmedKey := trimStr(k, maxSize)
		m[trimmedKey] = trimStr(v, maxSize)
	}
	return m
}

// nonEmptyTraits returns the number of non-empty keys and values in
// some traits.
func nonEmptyTraits(traits wrappers.Traits) int {
	var toTrim int
	for k, vals := range traits {
		if k != "" {
			toTrim++
		}
		for _, v := range vals {
			if v != "" {
				toTrim++
			}
		}
	}
	return toTrim
}

// trimTraits trims each key and value in some traits to a given length.
func trimTraits(traits wrappers.Traits, maxSize int) wrappers.Traits {
	for k, vals := range traits {
		delete(traits, k)
		trimmedKey := trimStr(k, maxSize)
		traits[trimmedKey] = trimStrSlice(vals, maxSize)
	}
	return traits
}

// TrimToMaxSize returns the SessionPrint event unmodified because there
// are no string fields to trim.
func (m *SessionPrint) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

// TrimToMaxSize trims the SessionStart event to the given maximum size.
// Currently assumes that the largest field will be InitialCommand and tries to
// trim that.
func (m *SessionStart) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.InitialCommand = nil
	out.Invited = nil

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := nonEmptyStrsInSlice(m.InitialCommand)
	maxFieldSize := maxSizePerField(maxSize, customFieldsCount)

	out.InitialCommand = trimStrSlice(m.InitialCommand, maxFieldSize)

	customFieldsCount = nonEmptyStrsInSlice(m.Invited)
	maxFieldSize = maxSizePerField(maxSize, customFieldsCount)
	out.Invited = trimStrSlice(m.Invited, maxFieldSize)

	return out
}

func (m *SessionEnd) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.InitialCommand = nil

	maxSize = adjustedMaxSize(out, maxSize)

	// Check how many custom fields are set.
	customFieldsCount := nonEmptyStrsInSlice(m.InitialCommand)
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.InitialCommand = trimStrSlice(m.InitialCommand, maxFieldsSize)

	return out
}

func (m *SessionUpload) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *SessionJoin) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *SessionLeave) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *SessionData) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *ClientDisconnect) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Reason = ""

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := nonEmptyStrs(m.Reason)
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Reason = trimStr(m.Reason, maxFieldsSize)

	return out
}

// TrimToMaxSize trims the DatabaseSessionQuery message content. The maxSize is used to calculate
// per-field max size where only user input message fields DatabaseQuery and DatabaseQueryParameters are taken into
// account.
func (m *DatabaseSessionQuery) TrimToMaxSize(maxSize int) AuditEvent {
	return trimEventToMaxSize(m, maxSize, func(m *DatabaseSessionQuery, out *DatabaseSessionQuery) fieldTrimmer {
		return fieldTrimmers{
			newStrTrimmer(m.DatabaseQuery, &out.DatabaseQuery),
			newStrSliceTrimmer(m.DatabaseQueryParameters, &out.DatabaseQueryParameters),
		}
	})
}

// TrimToMaxSize trims the Exec event to the given maximum size.
// Currently assumes that the largest field will be Command and tries to trim
// that.
func (m *Exec) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.CommandMetadata = CommandMetadata{}

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := m.CommandMetadata.nonEmptyStrs()
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.CommandMetadata = m.CommandMetadata.trimToMaxSize(maxFieldsSize)

	return out
}

// TrimToMaxSize trims the UserLogin event to the given maximum size.
// The initial implementation is to cover concerns that a malicious user could
// craft a request that creates error messages too large to be handled by the
// underlying storage and thus cause the events to be omitted entirely. See
// teleport-private#172.
func (m *UserLogin) TrimToMaxSize(maxSize int) AuditEvent {
	return trimEventToMaxSize(m, maxSize, func(m, out *UserLogin) fieldTrimmer {
		return newGenericTrimmer(&m.Status, &out.Status)
	})
}

func (m *UserDelete) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *UserReset) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *UserCreate) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Roles = nil

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := nonEmptyStrsInSlice(m.Roles)
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Roles = trimStrSlice(m.Roles, maxFieldsSize)

	return out
}

func (m *UserUpdate) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Roles = nil

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := nonEmptyStrsInSlice(m.Roles)
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Roles = trimStrSlice(m.Roles, maxFieldsSize)

	return out
}

func (m *UserPasswordChange) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *AccessRequestCreate) TrimToMaxSize(maxSize int) AuditEvent {
	return trimEventToMaxSize(m, maxSize, func(m, out *AccessRequestCreate) fieldTrimmer {
		return fieldTrimmers{
			newStrSliceTrimmer(m.Roles, &out.Roles),
			newStrTrimmer(m.Reason, &out.Reason),
			newStructTrimmer(m.Annotations, &out.Annotations),
			newStrTrimmer(m.SubmittedBy, &out.SubmittedBy),
			newDelegationTrimmer(m.Delegation, &out.Delegation),
		}
	})
}

func (m *AccessRequestExpire) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *AccessRequestResourceSearch) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.SearchAsRoles = nil
	out.Labels = nil
	out.PredicateExpression = ""
	out.SearchKeywords = nil

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := nonEmptyStrsInSlice(m.SearchAsRoles, m.SearchKeywords) +
		nonEmptyStrsInMap(m.Labels) +
		nonEmptyStrs(m.PredicateExpression)
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.SearchAsRoles = trimStrSlice(m.SearchAsRoles, maxFieldsSize)
	out.Labels = trimMap(m.Labels, maxFieldsSize)
	out.PredicateExpression = trimStr(m.PredicateExpression, maxFieldsSize)
	out.SearchKeywords = trimStrSlice(m.SearchKeywords, maxFieldsSize)

	return out
}

func (m *BillingCardCreate) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *BillingCardDelete) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *BillingInformationUpdate) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *BillingSubscriptionCancel) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *BillingAutoRenewOfferAccept) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *UserTokenCreate) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *Subsystem) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Name = ""
	out.Error = ""

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := nonEmptyStrs(m.Name, m.Error)
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Name = trimStr(m.Name, maxFieldsSize)
	out.Error = trimStr(m.Error, maxFieldsSize)

	return out
}

func (m *X11Forward) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *AgentForward) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *PortForward) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *AuthAttempt) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *SCP) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Path = ""
	out.CommandMetadata = CommandMetadata{}

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := nonEmptyStrs(m.Path) + m.CommandMetadata.nonEmptyStrs()
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Path = trimStr(m.Path, maxFieldsSize)
	out.CommandMetadata = m.CommandMetadata.trimToMaxSize(maxFieldsSize)

	return out
}

func (m *Resize) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *SessionCommand) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Path = ""
	out.Argv = nil

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := nonEmptyStrs(m.Path) + nonEmptyStrsInSlice(m.Argv)
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Path = trimStr(m.Path, maxFieldsSize)
	out.Argv = trimStrSlice(m.Argv, maxFieldsSize)

	return out
}

func (m *SessionDisk) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Path = ""

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := nonEmptyStrs(m.Path)
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Path = trimStr(m.Path, maxFieldsSize)

	return out
}

func (m *SessionNetwork) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *RoleCreate) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *RoleUpdate) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *RoleDelete) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *TrustedClusterCreate) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *TrustedClusterDelete) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *TrustedClusterTokenCreate) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *ProvisionTokenCreate) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Roles = nil

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := nonEmptyStrsInSlice(m.Roles)
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Roles = trimStrSlice(m.Roles, maxFieldsSize)

	return out
}

func (m *GithubConnectorCreate) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *GithubConnectorUpdate) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *GithubConnectorDelete) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *OIDCConnectorCreate) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *OIDCConnectorUpdate) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *OIDCConnectorDelete) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *SAMLConnectorCreate) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *SAMLConnectorUpdate) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *SAMLConnectorDelete) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *SessionReject) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Reason = ""

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := nonEmptyStrs(m.Reason)
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Reason = trimStr(m.Reason, maxFieldsSize)

	return out
}

func (m *AppSessionStart) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *AppSessionEnd) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *AppSessionChunk) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *AppSessionChunk) GetSessionChunkID() string {
	return m.SessionChunkID
}

func (m *AppSessionRequest) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Path = ""
	out.RawQuery = ""

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := nonEmptyStrs(m.Path, m.RawQuery)
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Path = trimStr(m.Path, maxFieldsSize)
	out.RawQuery = trimStr(m.RawQuery, maxFieldsSize)

	return out
}

func (m *AppSessionTargetDialDenied) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.TargetHost = ""
	out.ResolvedIPs = nil
	out.BlockedIP = ""
	out.BlockedPrefix = ""

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := nonEmptyStrs(m.TargetHost, m.BlockedIP, m.BlockedPrefix) + nonEmptyStrsInSlice(m.ResolvedIPs)
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.TargetHost = trimStr(m.TargetHost, maxFieldsSize)
	out.ResolvedIPs = trimStrSlice(m.ResolvedIPs, maxFieldsSize)
	out.BlockedIP = trimStr(m.BlockedIP, maxFieldsSize)
	out.BlockedPrefix = trimStr(m.BlockedPrefix, maxFieldsSize)

	return out
}

func (m *AppSessionDynamoDBRequest) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Path = ""
	out.RawQuery = ""
	out.Target = ""
	out.Body = nil

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := nonEmptyStrs(m.Path, m.RawQuery, m.Target) + m.Body.nonEmptyStrs()
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Path = trimStr(m.Path, maxFieldsSize)
	out.RawQuery = trimStr(m.RawQuery, maxFieldsSize)
	out.Target = trimStr(m.Target, maxFieldsSize)
	out.Body = m.Body.trimToMaxFieldSize(maxFieldsSize)

	return out
}

func (m *AppCreate) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *AppUpdate) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *AppDelete) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *DatabaseCreate) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *DatabaseUpdate) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *DatabaseDelete) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *DatabaseSessionStart) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Status = Status{}

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := m.Status.nonEmptyStrs()
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Status = m.Status.trimToMaxFieldSize(maxFieldsSize)

	return out
}

func (m *DatabaseSessionEnd) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *DatabaseSessionMalformedPacket) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Payload = nil

	maxSize = adjustedMaxSize(out, maxSize)

	var customFieldsCount int
	if len(m.Payload) != 0 {
		customFieldsCount++
	}
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Payload = []byte(trimStr(string(m.Payload), maxFieldsSize))

	return out
}

func (m *DatabasePermissionUpdate) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *DatabaseUserCreate) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Status = Status{}
	out.Username = ""
	out.Roles = nil

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := m.Status.nonEmptyStrs() + nonEmptyStrs(m.Username) + nonEmptyStrsInSlice(m.Roles)
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Status = m.Status.trimToMaxFieldSize(maxFieldsSize)
	out.Username = trimStr(m.Username, maxFieldsSize)
	out.Roles = trimStrSlice(m.Roles, maxFieldsSize)

	return out
}

func (m *DatabaseUserDeactivate) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Status = Status{}
	out.Username = ""

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := m.Status.nonEmptyStrs() + nonEmptyStrs(m.Username)
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Status = m.Status.trimToMaxFieldSize(maxFieldsSize)
	out.Username = trimStr(m.Username, maxFieldsSize)

	return out
}

func (m *PostgresParse) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.StatementName = ""
	out.Query = ""

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := nonEmptyStrs(m.StatementName, m.Query)
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.StatementName = trimStr(m.StatementName, maxFieldsSize)
	out.Query = trimStr(m.Query, maxFieldsSize)

	return out
}

func (m *PostgresBind) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.StatementName = ""
	out.PortalName = ""
	out.Parameters = nil

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := nonEmptyStrs(m.StatementName, m.PortalName) + nonEmptyStrsInSlice(m.Parameters)
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.StatementName = trimStr(m.StatementName, maxFieldsSize)
	out.PortalName = trimStr(m.PortalName, maxFieldsSize)
	out.Parameters = trimStrSlice(m.Parameters, maxFieldsSize)

	return out
}

func (m *PostgresExecute) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.PortalName = ""

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := nonEmptyStrs(m.PortalName)
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.PortalName = trimStr(m.PortalName, maxFieldsSize)

	return out
}

func (m *PostgresClose) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.StatementName = ""
	out.PortalName = ""

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := nonEmptyStrs(m.StatementName, m.PortalName)
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.StatementName = trimStr(m.StatementName, maxFieldsSize)
	out.PortalName = trimStr(m.PortalName, maxFieldsSize)

	return out
}

func (m *PostgresFunctionCall) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.FunctionArgs = nil

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := nonEmptyStrsInSlice(m.FunctionArgs)
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.FunctionArgs = trimStrSlice(m.FunctionArgs, maxFieldsSize)

	return out
}

func (m *MySQLStatementPrepare) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Query = ""

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := nonEmptyStrs(m.Query)
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Query = trimStr(m.Query, maxFieldsSize)

	return out
}

func (m *MySQLStatementExecute) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Parameters = nil

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := nonEmptyStrsInSlice(m.Parameters)
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Parameters = trimStrSlice(m.Parameters, maxFieldsSize)

	return out
}

func (m *MySQLStatementSendLongData) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *MySQLStatementClose) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *MySQLStatementReset) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *MySQLStatementFetch) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *MySQLStatementBulkExecute) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Parameters = nil

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := nonEmptyStrsInSlice(m.Parameters)
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Parameters = trimStrSlice(m.Parameters, maxFieldsSize)

	return out
}

func (m *MySQLInitDB) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.SchemaName = ""

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := nonEmptyStrs(m.SchemaName)
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.SchemaName = trimStr(m.SchemaName, maxFieldsSize)

	return out
}

func (m *MySQLCreateDB) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.SchemaName = ""

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := nonEmptyStrs(m.SchemaName)
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.SchemaName = trimStr(m.SchemaName, maxFieldsSize)

	return out
}

func (m *MySQLDropDB) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.SchemaName = ""

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := nonEmptyStrs(m.SchemaName)
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.SchemaName = trimStr(m.SchemaName, maxFieldsSize)

	return out
}

func (m *MySQLShutDown) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *MySQLProcessKill) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *MySQLDebug) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *MySQLRefresh) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Subcommand = ""

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := nonEmptyStrs(m.Subcommand)
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Subcommand = trimStr(m.Subcommand, maxFieldsSize)

	return out
}

func (m *SQLServerRPCRequest) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Procname = ""
	out.Parameters = nil

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := nonEmptyStrs(m.Procname) + nonEmptyStrsInSlice(m.Parameters)
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Procname = trimStr(m.Procname, maxFieldsSize)
	out.Parameters = trimStrSlice(m.Parameters, maxFieldsSize)

	return out
}

func (m *ElasticsearchRequest) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Path = ""
	out.RawQuery = ""
	out.Body = nil
	out.Headers = nil
	out.Target = ""
	out.Query = ""

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := nonEmptyStrs(m.Path, m.RawQuery, m.Target, m.Query) + nonEmptyTraits(m.Headers)
	if len(m.Body) != 0 {
		customFieldsCount++
	}
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Path = trimStr(m.Path, maxFieldsSize)
	out.RawQuery = trimStr(m.RawQuery, maxFieldsSize)
	out.Body = []byte(trimStr(string(m.Body), maxFieldsSize))
	out.Headers = trimTraits(m.Headers, maxFieldsSize)
	out.Target = trimStr(m.Target, maxFieldsSize)
	out.Query = trimStr(m.Query, maxFieldsSize)

	return out
}

func (m *OpenSearchRequest) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Path = ""
	out.RawQuery = ""
	out.Body = nil
	out.Headers = nil
	out.Target = ""
	out.Query = ""

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := nonEmptyStrs(m.Path, m.RawQuery, m.Target, m.Query) + nonEmptyTraits(m.Headers)
	if len(m.Body) != 0 {
		customFieldsCount++
	}
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Path = trimStr(m.Path, maxFieldsSize)
	out.RawQuery = trimStr(m.RawQuery, maxFieldsSize)
	out.Body = []byte(trimStr(string(m.Body), maxFieldsSize))
	out.Headers = trimTraits(m.Headers, maxFieldsSize)
	out.Target = trimStr(m.Target, maxFieldsSize)
	out.Query = trimStr(m.Query, maxFieldsSize)

	return out
}

func (m *DynamoDBRequest) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Path = ""
	out.RawQuery = ""
	out.Body = nil
	out.Target = ""

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := nonEmptyStrs(m.Path, m.RawQuery, m.Target) + m.Body.nonEmptyStrs()
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Path = trimStr(m.Path, maxFieldsSize)
	out.RawQuery = trimStr(m.RawQuery, maxFieldsSize)
	out.Body = m.Body.trimToMaxFieldSize(maxFieldsSize)
	out.Target = trimStr(m.Target, maxFieldsSize)

	return out
}

func (m *KubeRequest) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.RequestPath = ""
	out.ResourceAPIGroup = ""
	out.ResourceNamespace = ""
	out.ResourceName = ""

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := nonEmptyStrs(m.RequestPath, m.ResourceAPIGroup, m.ResourceNamespace, m.ResourceName)
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.RequestPath = trimStr(m.RequestPath, maxFieldsSize)
	out.ResourceAPIGroup = trimStr(m.ResourceAPIGroup, maxFieldsSize)
	out.ResourceNamespace = trimStr(m.ResourceNamespace, maxFieldsSize)
	out.ResourceName = trimStr(m.ResourceName, maxFieldsSize)

	return out
}

func (m *MFADeviceAdd) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *MFADeviceDelete) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *DeviceEvent) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Status = &Status{}

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := m.Status.nonEmptyStrs()
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	status := m.Status.trimToMaxFieldSize(maxFieldsSize)
	out.Status = &status

	return out
}

func (m *DeviceEvent2) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Status = Status{}

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := m.Status.nonEmptyStrs()
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Status = m.Status.trimToMaxFieldSize(maxFieldsSize)

	return out
}

func (m *LockCreate) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *LockDelete) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *RecoveryCodeGenerate) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *RecoveryCodeUsed) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Status = Status{}

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := m.Status.nonEmptyStrs()
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Status = m.Status.trimToMaxFieldSize(maxFieldsSize)

	return out
}

func (m *WindowsDesktopSessionStart) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Status = Status{}
	out.Domain = ""
	out.WindowsUser = ""
	out.DesktopLabels = nil
	out.DesktopName = ""

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := m.Status.nonEmptyStrs() +
		nonEmptyStrs(m.Domain, m.WindowsUser, m.DesktopName) +
		nonEmptyStrsInMap(m.DesktopLabels)
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Status = m.Status.trimToMaxFieldSize(maxFieldsSize)
	out.Domain = trimStr(m.Domain, maxFieldsSize)
	out.WindowsUser = trimStr(m.WindowsUser, maxFieldsSize)
	out.DesktopLabels = trimMap(m.DesktopLabels, maxFieldsSize)
	out.DesktopName = trimStr(m.DesktopName, maxFieldsSize)

	return out
}

func (m *WindowsDesktopSessionEnd) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Domain = ""
	out.WindowsUser = ""
	out.DesktopLabels = nil
	out.DesktopName = ""
	out.Participants = nil

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := nonEmptyStrs(m.Domain, m.WindowsUser, m.DesktopName) +
		nonEmptyStrsInMap(m.DesktopLabels) +
		nonEmptyStrsInSlice(m.Participants)
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Domain = trimStr(m.Domain, maxFieldsSize)
	out.WindowsUser = trimStr(m.WindowsUser, maxFieldsSize)
	out.DesktopLabels = trimMap(m.DesktopLabels, maxFieldsSize)
	out.DesktopName = trimStr(m.DesktopName, maxFieldsSize)
	out.Participants = trimStrSlice(m.Participants, maxFieldsSize)

	return out
}

func (m *LinuxDesktopSessionStart) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Status = Status{}
	out.LinuxUser = ""
	out.DesktopLabels = nil
	out.DesktopName = ""

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := m.Status.nonEmptyStrs() +
		nonEmptyStrs(m.LinuxUser, m.DesktopName) +
		nonEmptyStrsInMap(m.DesktopLabels)
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Status = m.Status.trimToMaxFieldSize(maxFieldsSize)
	out.LinuxUser = trimStr(m.LinuxUser, maxFieldsSize)
	out.DesktopLabels = trimMap(m.DesktopLabels, maxFieldsSize)
	out.DesktopName = trimStr(m.DesktopName, maxFieldsSize)

	return out
}

func (m *LinuxDesktopSessionEnd) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.LinuxUser = ""
	out.DesktopLabels = nil
	out.DesktopName = ""
	out.Participants = nil

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := nonEmptyStrs(m.LinuxUser, m.DesktopName) +
		nonEmptyStrsInMap(m.DesktopLabels) +
		nonEmptyStrsInSlice(m.Participants)
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.LinuxUser = trimStr(m.LinuxUser, maxFieldsSize)
	out.DesktopLabels = trimMap(m.DesktopLabels, maxFieldsSize)
	out.DesktopName = trimStr(m.DesktopName, maxFieldsSize)
	out.Participants = trimStrSlice(m.Participants, maxFieldsSize)

	return out
}

func (m *DesktopClipboardSend) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *DesktopClipboardReceive) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *SessionConnect) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *AccessRequestDelete) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *CertificateCreate) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *DesktopRecording) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Message = nil

	maxSize = adjustedMaxSize(out, maxSize)

	var customFieldsCount int
	if len(m.Message) != 0 {
		customFieldsCount++
	}
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Message = []byte(trimStr(string(m.Message), maxFieldsSize))

	return out
}

func (m *RenewableCertificateGenerationMismatch) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *SFTP) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.WorkingDirectory = ""
	out.Path = ""
	out.TargetPath = ""
	out.Error = ""

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := nonEmptyStrs(m.WorkingDirectory, m.Path, m.TargetPath, m.Error)
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.WorkingDirectory = trimStr(m.WorkingDirectory, maxFieldsSize)
	out.Path = trimStr(m.Path, maxFieldsSize)
	out.TargetPath = trimStr(m.TargetPath, maxFieldsSize)
	out.Error = trimStr(m.Error, maxFieldsSize)

	return out
}

func (m *UpgradeWindowStartUpdate) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *EnvironmentProfileUpdate) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *SessionRecordingAccess) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *SSMRun) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Status = ""
	out.StandardOutput = ""
	out.StandardError = ""
	out.InvocationURL = ""

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := nonEmptyStrs(m.Status, m.StandardOutput, m.StandardError, m.InvocationURL)
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Status = trimStr(m.Status, maxFieldsSize)
	out.StandardOutput = trimStr(m.StandardOutput, maxFieldsSize)
	out.StandardError = trimStr(m.StandardError, maxFieldsSize)
	out.InvocationURL = trimStr(m.InvocationURL, maxFieldsSize)

	return out
}

func (m *AzureRun) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.StandardOutput = ""
	out.StandardError = ""
	out.APIError = ""

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := nonEmptyStrs(m.StandardOutput, m.StandardError, m.APIError)
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.StandardOutput = trimStr(m.StandardOutput, maxFieldsSize)
	out.StandardError = trimStr(m.StandardError, maxFieldsSize)
	out.APIError = trimStr(m.APIError, maxFieldsSize)

	return out
}

func (m *KubernetesClusterCreate) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *KubernetesClusterUpdate) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *KubernetesClusterDelete) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *DesktopSharedDirectoryStart) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.DirectoryName = ""
	out.DesktopName = ""

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := nonEmptyStrs(m.DirectoryName, m.DesktopName)
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.DirectoryName = trimStr(m.DirectoryName, maxFieldsSize)
	out.DesktopName = trimStr(m.DesktopName, maxFieldsSize)

	return out
}

func (m *DesktopSharedDirectoryRead) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.DirectoryName = ""
	out.Path = ""

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := nonEmptyStrs(m.DirectoryName, m.Path)
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.DirectoryName = trimStr(m.DirectoryName, maxFieldsSize)
	out.Path = trimStr(m.Path, maxFieldsSize)

	return out
}

func (m *DesktopSharedDirectoryWrite) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.DirectoryName = ""
	out.Path = ""

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := nonEmptyStrs(m.DirectoryName, m.Path)
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.DirectoryName = trimStr(m.DirectoryName, maxFieldsSize)
	out.Path = trimStr(m.Path, maxFieldsSize)

	return out
}

func (m *BotJoin) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Attributes = nil

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := m.Attributes.nonEmptyStrs()
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Attributes = m.Attributes.trimToMaxFieldSize(maxFieldsSize)

	return out
}

func (m *InstanceJoin) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Status = Status{}

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := m.Status.nonEmptyStrs()
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Status = m.Status.trimToMaxFieldSize(maxFieldsSize)

	return out
}

func (m *BotCreate) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *BotUpdate) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *BotDelete) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *LoginRuleCreate) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *LoginRuleDelete) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *SAMLIdPAuthAttempt) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Status = Status{}

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := m.Status.nonEmptyStrs()
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Status = m.Status.trimToMaxFieldSize(maxFieldsSize)

	return out
}

func (m *SAMLIdPServiceProviderCreate) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *SAMLIdPServiceProviderUpdate) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *SAMLIdPServiceProviderDelete) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *SAMLIdPServiceProviderDeleteAll) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *OktaResourcesUpdate) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *OktaSyncFailure) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Status = Status{}

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := m.Status.nonEmptyStrs()
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Status = m.Status.trimToMaxFieldSize(maxFieldsSize)

	return out
}

func (m *OktaAssignmentResult) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Status = Status{}

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := m.Status.nonEmptyStrs()
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Status = m.Status.trimToMaxFieldSize(maxFieldsSize)

	return out
}

func (m *OktaUserSync) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Status = Status{}

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := m.Status.nonEmptyStrs()
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Status = m.Status.trimToMaxFieldSize(maxFieldsSize)

	return out
}

func (m *OktaAccessListSync) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Status = Status{}

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := m.Status.nonEmptyStrs()
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Status = m.Status.trimToMaxFieldSize(maxFieldsSize)

	return out
}

func (m *AccessPathChanged) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

// TrimToMaxSize implements AuditEvent.
func (m *AccessGraphAlertCreated) TrimToMaxSize(maxSize int) AuditEvent {
	return trimEventToMaxSize(m, maxSize, func(m, out *AccessGraphAlertCreated) fieldTrimmer {
		return fieldTrimmers{
			newStrTrimmer(m.AlertID, &out.AlertID),
			newStrTrimmer(m.Kind, &out.Kind),
			newStrTrimmer(m.Title, &out.Title),
			newStrTrimmer(m.Description, &out.Description),
			newStrTrimmer(m.Severity, &out.Severity),
			newStrTrimmer(m.Source, &out.Source),
			newStrTrimmer(m.AffectedEntityName, &out.AffectedEntityName),
			newStrTrimmer(m.AffectedEntityType, &out.AffectedEntityType),
			newStrTrimmer(m.AffectedEntityResource, &out.AffectedEntityResource),
			newStrTrimmer(m.AlertSessionID, &out.AlertSessionID),
			newStrTrimmer(m.AlertSessionType, &out.AlertSessionType),
		}
	})
}

func (m *AccessListCreate) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Status = Status{}

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := m.Status.nonEmptyStrs()
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Status = m.Status.trimToMaxFieldSize(maxFieldsSize)

	return out
}

func (m *AccessListUpdate) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Status = Status{}

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := m.Status.nonEmptyStrs()
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Status = m.Status.trimToMaxFieldSize(maxFieldsSize)

	return out
}

func (m *AccessListDelete) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Status = Status{}

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := m.Status.nonEmptyStrs()
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Status = m.Status.trimToMaxFieldSize(maxFieldsSize)

	return out
}

func (m *AccessListReview) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Status = Status{}

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := m.Status.nonEmptyStrs()
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Status = m.Status.trimToMaxFieldSize(maxFieldsSize)

	return out
}

func (m *AccessListMemberCreate) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Status = Status{}

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := m.Status.nonEmptyStrs()
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Status = m.Status.trimToMaxFieldSize(maxFieldsSize)

	return out
}

func (m *AccessListMemberUpdate) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Status = Status{}

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := m.Status.nonEmptyStrs()
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Status = m.Status.trimToMaxFieldSize(maxFieldsSize)

	return out
}

func (m *AccessListMemberDelete) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Status = Status{}

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := m.Status.nonEmptyStrs()
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Status = m.Status.trimToMaxFieldSize(maxFieldsSize)

	return out
}

func (m *AccessListMemberDeleteAllForAccessList) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Status = Status{}

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := m.Status.nonEmptyStrs()
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Status = m.Status.trimToMaxFieldSize(maxFieldsSize)

	return out
}

func (m *UserLoginAccessListInvalid) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Status = Status{}

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := m.Status.nonEmptyStrs()
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Status = m.Status.trimToMaxFieldSize(maxFieldsSize)

	return out
}

func (m *AuditQueryRun) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Status = Status{}
	out.Name = ""
	out.Query = ""

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := m.Status.nonEmptyStrs() + nonEmptyStrs(m.Name, m.Query)
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Status = m.Status.trimToMaxFieldSize(maxFieldsSize)
	out.Name = trimStr(m.Name, maxFieldsSize)
	out.Query = trimStr(m.Query, maxFieldsSize)

	return out
}

func (m *SecurityReportRun) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Status = Status{}

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := m.Status.nonEmptyStrs()
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Status = m.Status.trimToMaxFieldSize(maxFieldsSize)

	return out
}

func (m *ExternalAuditStorageEnable) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *ExternalAuditStorageDisable) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *CreateMFAAuthChallenge) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *ValidateMFAAuthResponse) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *SPIFFESVIDIssued) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.SPIFFEID = ""
	out.DNSSANs = nil
	out.IPSANs = nil
	out.SVIDType = ""
	out.Hint = ""

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := nonEmptyStrs(m.SPIFFEID, m.SVIDType, m.Hint) + nonEmptyStrsInSlice(m.DNSSANs, m.IPSANs)
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.SPIFFEID = trimStr(m.SPIFFEID, maxFieldsSize)
	out.DNSSANs = trimStrSlice(m.DNSSANs, maxFieldsSize)
	out.IPSANs = trimStrSlice(m.IPSANs, maxFieldsSize)
	out.SVIDType = trimStr(m.SVIDType, maxFieldsSize)
	out.Hint = trimStr(m.Hint, maxFieldsSize)

	return out
}

func (m *AuthPreferenceUpdate) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *ClusterNetworkingConfigUpdate) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Status = Status{}

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := m.Status.nonEmptyStrs()
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Status = m.Status.trimToMaxFieldSize(maxFieldsSize)

	return out
}

func (m *SessionRecordingConfigUpdate) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Status = Status{}

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := m.Status.nonEmptyStrs()
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Status = m.Status.trimToMaxFieldSize(maxFieldsSize)

	return out
}

func (m *AccessGraphSettingsUpdate) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Status = Status{}

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := m.Status.nonEmptyStrs()
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Status = m.Status.trimToMaxFieldSize(maxFieldsSize)

	return out
}

func (m *SpannerRPC) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Status = Status{}
	out.Procedure = ""
	out.Args = nil

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := m.Status.nonEmptyStrs() + nonEmptyStrs(m.Procedure) + m.Args.nonEmptyStrs()
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Status = m.Status.trimToMaxFieldSize(maxFieldsSize)
	out.Procedure = trimStr(m.Procedure, maxFieldsSize)
	out.Args = m.Args.trimToMaxFieldSize(maxFieldsSize)

	return out
}

func (m *DatabaseSessionCommandResult) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *Unknown) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Data = ""

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := nonEmptyStrs(m.Data)
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Data = trimStr(m.Data, maxFieldsSize)

	return out
}

func (m *CassandraBatch) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Keyspace = ""
	out.BatchType = ""

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := nonEmptyStrs(m.Keyspace, m.BatchType)
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Keyspace = trimStr(m.Keyspace, maxFieldsSize)
	out.BatchType = trimStr(m.BatchType, maxFieldsSize)

	return out
}

func (m *CassandraRegister) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.EventTypes = nil

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := nonEmptyStrsInSlice(m.EventTypes)
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.EventTypes = trimStrSlice(m.EventTypes, maxFieldsSize)

	return out
}

func (m *CassandraPrepare) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Query = ""
	out.Keyspace = ""

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := nonEmptyStrs(m.Query, m.Keyspace)
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Query = trimStr(m.Query, maxFieldsSize)
	out.Keyspace = trimStr(m.Keyspace, maxFieldsSize)

	return out
}

func (m *CassandraExecute) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *DiscoveryConfigCreate) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *DiscoveryConfigUpdate) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *DiscoveryConfigDelete) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *DiscoveryConfigDeleteAll) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *IntegrationCreate) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *IntegrationUpdate) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *IntegrationDelete) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *SPIFFEFederationCreate) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *SPIFFEFederationDelete) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *PluginCreate) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *PluginUpdate) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *PluginDelete) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *StaticHostUserCreate) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *StaticHostUserUpdate) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *StaticHostUserDelete) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *CrownJewelCreate) TrimToMaxSize(_ int) AuditEvent {
	return m
}

func (m *CrownJewelUpdate) TrimToMaxSize(_ int) AuditEvent {
	return m
}

func (m *CrownJewelDelete) TrimToMaxSize(_ int) AuditEvent {
	return m
}

func (m *UserTaskCreate) TrimToMaxSize(_ int) AuditEvent {
	return m
}

func (m *UserTaskUpdate) TrimToMaxSize(_ int) AuditEvent {
	return m
}

func (m *UserTaskDelete) TrimToMaxSize(_ int) AuditEvent {
	return m
}

func (m *SFTPSummary) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)

	var customFieldsCount int
	for i := range out.FileTransferStats {
		if out.FileTransferStats[i].Path != "" {
			customFieldsCount++
			out.FileTransferStats[i].Path = ""
		}
	}

	maxSize = adjustedMaxSize(out, maxSize)
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	for i := range out.FileTransferStats {
		out.FileTransferStats[i].Path = trimStr(out.FileTransferStats[i].Path, maxFieldsSize)
	}

	return out
}

func (m *AutoUpdateConfigCreate) TrimToMaxSize(_ int) AuditEvent {
	return m
}

func (m *AutoUpdateConfigUpdate) TrimToMaxSize(_ int) AuditEvent {
	return m
}

func (m *AutoUpdateConfigDelete) TrimToMaxSize(_ int) AuditEvent {
	return m
}

func (m *AutoUpdateVersionCreate) TrimToMaxSize(_ int) AuditEvent {
	return m
}

func (m *AutoUpdateVersionUpdate) TrimToMaxSize(_ int) AuditEvent {
	return m
}

func (m *AutoUpdateVersionDelete) TrimToMaxSize(_ int) AuditEvent {
	return m
}

func (m *AutoUpdateAgentRolloutTrigger) TrimToMaxSize(_ int) AuditEvent {
	return m
}

func (m *AutoUpdateAgentRolloutForceDone) TrimToMaxSize(_ int) AuditEvent {
	return m
}

func (m *AutoUpdateAgentRolloutRollback) TrimToMaxSize(_ int) AuditEvent {
	return m
}

func (m *ContactCreate) TrimToMaxSize(_ int) AuditEvent {
	return m
}

func (m *ContactDelete) TrimToMaxSize(_ int) AuditEvent {
	return m
}

func (m *WorkloadIdentityCreate) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.WorkloadIdentityData = nil

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := m.WorkloadIdentityData.nonEmptyStrs()
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.WorkloadIdentityData = m.WorkloadIdentityData.trimToMaxFieldSize(maxFieldsSize)

	return out
}

func (m *WorkloadIdentityUpdate) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.WorkloadIdentityData = nil

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := m.WorkloadIdentityData.nonEmptyStrs()
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.WorkloadIdentityData = m.WorkloadIdentityData.trimToMaxFieldSize(maxFieldsSize)

	return out
}

func (m *WorkloadIdentityDelete) TrimToMaxSize(_ int) AuditEvent {
	return m
}

func (m *WorkloadIdentityX509RevocationCreate) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Reason = ""

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := nonEmptyStrs(m.Reason)
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Reason = trimStr(m.Reason, maxFieldsSize)

	return m
}

func (m *WorkloadIdentityX509RevocationUpdate) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Reason = ""

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := nonEmptyStrs(m.Reason)
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Reason = trimStr(m.Reason, maxFieldsSize)

	return m
}

func (m *WorkloadIdentityX509RevocationDelete) TrimToMaxSize(_ int) AuditEvent {
	return m
}

func (m *GitCommand) TrimToMaxSize(_ int) AuditEvent {
	return m
}

func (m *GitLogin) TrimToMaxSize(maxSize int) AuditEvent {
	return trimEventToMaxSize(m, maxSize, func(m, out *GitLogin) fieldTrimmer {
		return fieldTrimmers{
			newGenericTrimmer(&m.Status, &out.Status),
		}
	})
}

func (m *GitAccess) TrimToMaxSize(_ int) AuditEvent {
	return m
}

func (m *GitSessionChunk) TrimToMaxSize(_ int) AuditEvent {
	return m
}

func (m *GitHTTPRequest) TrimToMaxSize(maxSize int) AuditEvent {
	return trimEventToMaxSize(m, maxSize, func(m, out *GitHTTPRequest) fieldTrimmer {
		return fieldTrimmers{
			newStrTrimmer(m.Url, &out.Url),
			newStrTrimmer(m.GraphqlQuery, &out.GraphqlQuery),
			newGenericTrimmer(&m.Status, &out.Status),
		}
	})
}

// TrimToMaxSize implements [AuditEvent].
func (m *StableUNIXUserCreate) TrimToMaxSize(int) AuditEvent {
	return m
}

func (m *AWSICResourceSync) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}
	out := utils.CloneProtoMsg(m)
	out.Status = Status{}
	maxSize = adjustedMaxSize(out, maxSize)
	customFieldsCount := m.Status.nonEmptyStrs()
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)
	out.Status = m.Status.trimToMaxFieldSize(maxFieldsSize)
	return out
}

func (m *HealthCheckConfigCreate) TrimToMaxSize(int) AuditEvent {
	return m
}

func (m *HealthCheckConfigUpdate) TrimToMaxSize(int) AuditEvent {
	return m
}

func (m *HealthCheckConfigDelete) TrimToMaxSize(int) AuditEvent {
	return m
}

// TrimToMaxSize implements [AuditEvent].
func (m *WorkloadIdentityX509IssuerOverrideCreate) TrimToMaxSize(int) AuditEvent {
	return m
}

// TrimToMaxSize implements [AuditEvent].
func (m *WorkloadIdentityX509IssuerOverrideDelete) TrimToMaxSize(int) AuditEvent {
	return m
}

func (m *SigstorePolicyCreate) TrimToMaxSize(int) AuditEvent {
	return m
}

func (m *SigstorePolicyUpdate) TrimToMaxSize(int) AuditEvent {
	return m
}

func (m *SigstorePolicyDelete) TrimToMaxSize(int) AuditEvent {
	return m
}

func (m *MCPSessionStart) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

func (m *MCPSessionEnd) TrimToMaxSize(maxSize int) AuditEvent {
	return trimEventToMaxSize(m, maxSize, func(m, out *MCPSessionEnd) fieldTrimmer {
		return fieldTrimmers{
			newGenericTrimmer(&m.Status, &out.Status),
			newTraitsTrimmer(m.Headers, &out.Headers),
		}
	})
}

func (m *MCPJSONRPCMessage) nonEmptyStrs() int {
	if m == nil {
		return 0
	}
	return nonEmptyStrs(m.JSONRPC, m.ID, m.Method) + m.Params.nonEmptyStrs()
}

func (m *MCPJSONRPCMessage) trimToMaxFieldSize(maxFieldsSize int) MCPJSONRPCMessage {
	if m == nil {
		return MCPJSONRPCMessage{}
	}

	out := MCPJSONRPCMessage{}
	out.JSONRPC = trimStr(m.JSONRPC, maxFieldsSize)
	out.ID = trimStr(m.ID, maxFieldsSize)
	out.Method = trimStr(m.Method, maxFieldsSize)
	out.Params = m.Params.trimToMaxFieldSize(maxFieldsSize)
	return out
}

func (m *MCPSessionRequest) TrimToMaxSize(maxSize int) AuditEvent {
	return trimEventToMaxSize(m, maxSize, func(m, out *MCPSessionRequest) fieldTrimmer {
		return fieldTrimmers{
			newGenericTrimmer(&m.Message, &out.Message),
			newGenericTrimmer(&m.Status, &out.Status),
			newTraitsTrimmer(m.Headers, &out.Headers),
		}
	})
}

func (m *MCPSessionNotification) TrimToMaxSize(maxSize int) AuditEvent {
	return trimEventToMaxSize(m, maxSize, func(m, out *MCPSessionNotification) fieldTrimmer {
		return fieldTrimmers{
			newGenericTrimmer(&m.Message, &out.Message),
			newGenericTrimmer(&m.Status, &out.Status),
			newTraitsTrimmer(m.Headers, &out.Headers),
		}
	})
}

func (m *MCPSessionListenSSEStream) TrimToMaxSize(maxSize int) AuditEvent {
	return trimEventToMaxSize(m, maxSize, func(m, out *MCPSessionListenSSEStream) fieldTrimmer {
		return fieldTrimmers{
			newGenericTrimmer(&m.Status, &out.Status),
			newTraitsTrimmer(m.Headers, &out.Headers),
		}
	})
}

func (m *MCPSessionInvalidHTTPRequest) TrimToMaxSize(maxSize int) AuditEvent {
	return trimEventToMaxSize(m, maxSize, func(m, out *MCPSessionInvalidHTTPRequest) fieldTrimmer {
		return fieldTrimmers{
			newStrTrimmer(m.Path, &out.Path),
			newStrTrimmer(m.RawQuery, &out.RawQuery),
			newTraitsTrimmer(m.Headers, &out.Headers),
			newBytesTrimmer(m.Body, &out.Body),
		}
	})
}

func (m *BoundKeypairRecovery) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}
	out := utils.CloneProtoMsg(m)
	out.Status = Status{}
	out.TokenName = ""
	out.BotName = ""
	out.PublicKey = ""

	maxSize = adjustedMaxSize(out, maxSize)
	customFieldsCount := m.Status.nonEmptyStrs() + nonEmptyStrs(m.TokenName, m.BotName, m.PublicKey)
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Status = m.Status.trimToMaxFieldSize(maxFieldsSize)
	out.TokenName = trimStr(m.TokenName, maxFieldsSize)
	out.BotName = trimStr(m.BotName, maxFieldsSize)
	out.PublicKey = trimStr(m.PublicKey, maxFieldsSize)
	return out
}

func (m *BoundKeypairRotation) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}
	out := utils.CloneProtoMsg(m)
	out.Status = Status{}
	out.TokenName = ""
	out.BotName = ""
	out.PreviousPublicKey = ""
	out.NewPublicKey = ""

	maxSize = adjustedMaxSize(out, maxSize)
	customFieldsCount := m.Status.nonEmptyStrs() + nonEmptyStrs(m.TokenName, m.BotName, m.PreviousPublicKey, m.NewPublicKey)
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Status = m.Status.trimToMaxFieldSize(maxFieldsSize)
	out.TokenName = trimStr(m.TokenName, maxFieldsSize)
	out.BotName = trimStr(m.BotName, maxFieldsSize)
	out.PreviousPublicKey = trimStr(m.PreviousPublicKey, maxFieldsSize)
	out.NewPublicKey = trimStr(m.NewPublicKey, maxFieldsSize)
	return out
}

func (m *BoundKeypairJoinStateVerificationFailed) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}
	out := utils.CloneProtoMsg(m)
	out.Status = Status{}
	out.TokenName = ""
	out.BotName = ""

	maxSize = adjustedMaxSize(out, maxSize)
	customFieldsCount := m.Status.nonEmptyStrs() + nonEmptyStrs(m.TokenName, m.BotName)
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Status = m.Status.trimToMaxFieldSize(maxFieldsSize)
	out.TokenName = trimStr(m.TokenName, maxFieldsSize)
	out.BotName = trimStr(m.BotName, maxFieldsSize)
	return out
}

func placeholder[T any](p *T) *T {
	if p == nil {
		return nil
	}
	var empty T
	return &empty
}

func (m *SCIMResourceEvent) TrimToMaxSize(maxSize int) AuditEvent {
	if m.Size() <= maxSize {
		return m
	}

	trimmed := utils.CloneProtoMsg(m)
	trimmed.Status = Status{}
	trimmed.SCIMCommonData = SCIMCommonData{
		Request:  placeholder(m.Request),
		Response: placeholder(m.Response),
	}
	trimmed.TeleportID = ""
	trimmed.ExternalID = ""
	trimmed.Display = ""

	maxSize = adjustedMaxSize(trimmed, maxSize)

	trimmableFieldCount := m.Status.nonEmptyStrs() +
		m.SCIMCommonData.nonEmptyFields() +
		nonEmptyStrs(
			m.TeleportID,
			m.ExternalID,
			m.Display)
	maxFieldsSize := maxSizePerField(maxSize, trimmableFieldCount)

	trimmed.Status = m.Status.trimToMaxFieldSize(maxFieldsSize)
	trimmed.SCIMCommonData = m.SCIMCommonData.trimToMaxFieldSize(maxFieldsSize)
	trimmed.TeleportID = trimStr(m.TeleportID, maxFieldsSize)
	trimmed.ExternalID = trimStr(m.ExternalID, maxFieldsSize)
	trimmed.Display = trimStr(m.Display, maxFieldsSize)

	return trimmed
}

func (m *SCIMListingEvent) TrimToMaxSize(maxSize int) AuditEvent {
	if m.Size() <= maxSize {
		return m
	}

	trimmed := utils.CloneProtoMsg(m)
	trimmed.Status = Status{}
	trimmed.SCIMCommonData = SCIMCommonData{
		Request:  placeholder(m.Request),
		Response: placeholder(m.Response),
	}
	trimmed.Filter = ""

	maxSize = adjustedMaxSize(trimmed, maxSize)
	trimmableFieldCount := m.Status.nonEmptyStrs() +
		m.SCIMCommonData.nonEmptyFields() +
		nonEmptyStrs(m.Filter)
	maxFieldsSize := maxSizePerField(maxSize, trimmableFieldCount)

	trimmed.Status = m.Status.trimToMaxFieldSize(maxFieldsSize)
	trimmed.SCIMCommonData = m.SCIMCommonData.trimToMaxFieldSize(maxFieldsSize)
	trimmed.Filter = trimStr(m.Filter, maxFieldsSize)

	return trimmed
}

func (c *SCIMCommonData) nonEmptyFields() int {
	acc := nonEmptyStrs(c.Integration, c.ResourceType)
	if req := c.Request; req != nil {
		acc += nonEmptyStrs(req.ID, req.SourceAddress, req.Method, req.Path, req.Query, req.UserAgent)
		acc += req.Body.nonEmptyStrs()
	}

	if resp := c.Response; resp != nil {
		acc += resp.Body.nonEmptyStrs()
	}
	return acc
}

func (c *SCIMCommonData) trimToMaxFieldSize(maxFieldSize int) SCIMCommonData {
	if c == nil {
		return SCIMCommonData{}
	}

	trimmed := *utils.CloneProtoMsg(c)
	trimmed.ResourceType = trimStr(c.ResourceType, maxFieldSize)
	trimmed.Integration = trimStr(c.Integration, maxFieldSize)

	if r := trimmed.Request; r != nil {
		r.ID = trimStr(r.ID, maxFieldSize)
		r.SourceAddress = trimStr(r.SourceAddress, maxFieldSize)
		r.UserAgent = trimStr(r.UserAgent, maxFieldSize)
		r.Method = trimStr(r.Method, maxFieldSize)
		r.Path = trimStr(r.Path, maxFieldSize)
		r.Query = trimStr(r.Query, maxFieldSize)
		r.Body = r.Body.trimToMaxFieldSize(maxFieldSize)
	}

	if resp := trimmed.Response; resp != nil {
		resp.Body = resp.Body.trimToMaxFieldSize(maxFieldSize)
	}

	return trimmed
}

func (m *ClientIPRestrictionsUpdate) TrimToMaxSize(int) AuditEvent {
	return m
}

func (m *VnetConfigCreate) TrimToMaxSize(int) AuditEvent {
	return m
}

func (m *VnetConfigUpdate) TrimToMaxSize(int) AuditEvent {
	return m
}

func (m *VnetConfigDelete) TrimToMaxSize(int) AuditEvent {
	return m
}

func (m *WorkloadClusterCreate) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	// This should never happen, but guard to prevent panics
	if m.Payload == nil {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Payload = nil

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := m.Payload.nonEmptyStrs()
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Payload = m.Payload.trimToMaxFieldSize(maxFieldsSize)

	return out
}

func (m *WorkloadClusterUpdate) TrimToMaxSize(maxSize int) AuditEvent {
	size := m.Size()
	if size <= maxSize {
		return m
	}

	// This should never happen, but guard to prevent panics
	if m.Payload == nil {
		return m
	}

	out := utils.CloneProtoMsg(m)
	out.Payload = nil

	maxSize = adjustedMaxSize(out, maxSize)

	customFieldsCount := m.Payload.nonEmptyStrs()
	maxFieldsSize := maxSizePerField(maxSize, customFieldsCount)

	out.Payload = m.Payload.trimToMaxFieldSize(maxFieldsSize)

	return out
}

func (m *WorkloadClusterDelete) TrimToMaxSize(_ int) AuditEvent {
	return m
}

func (m *InferenceModelCreate) TrimToMaxSize(_ int) AuditEvent {
	return m
}

func (m *InferenceModelUpdate) TrimToMaxSize(_ int) AuditEvent {
	return m
}

func (m *InferenceModelDelete) TrimToMaxSize(_ int) AuditEvent {
	return m
}

func (m *InferenceSecretCreate) TrimToMaxSize(_ int) AuditEvent {
	return m
}

func (m *InferenceSecretUpdate) TrimToMaxSize(_ int) AuditEvent {
	return m
}

func (m *InferenceSecretDelete) TrimToMaxSize(_ int) AuditEvent {
	return m
}

func (m *MCPOAuthClientSecretCreate) TrimToMaxSize(_ int) AuditEvent {
	return m
}

func (m *MCPOAuthClientSecretUpdate) TrimToMaxSize(_ int) AuditEvent {
	return m
}

func (m *MCPOAuthClientSecretDelete) TrimToMaxSize(_ int) AuditEvent {
	return m
}

func (m *InferencePolicyCreate) TrimToMaxSize(_ int) AuditEvent {
	return m
}

func (m *InferencePolicyUpdate) TrimToMaxSize(_ int) AuditEvent {
	return m
}

func (m *InferencePolicyDelete) TrimToMaxSize(_ int) AuditEvent {
	return m
}

func (m *RetrievalModelCreate) TrimToMaxSize(_ int) AuditEvent {
	return m
}

func (m *RetrievalModelUpdate) TrimToMaxSize(_ int) AuditEvent {
	return m
}

func (m *RetrievalModelDelete) TrimToMaxSize(_ int) AuditEvent {
	return m
}

func (m *SessionSummarized) TrimToMaxSize(_ int) AuditEvent {
	return m
}

func (m *BeamCreated) TrimToMaxSize(_ int) AuditEvent {
	return m
}

func (m *BeamDestroyed) TrimToMaxSize(_ int) AuditEvent {
	return m
}

func (m *CertAuthorityOverrideEvent) TrimToMaxSize(maxSize int) AuditEvent {
	return trimEventToMaxSize(m, maxSize, func(m, out *CertAuthorityOverrideEvent) fieldTrimmer {
		return fieldTrimmers{
			newStrTrimmer(m.Status.Error, &out.Status.Error),
			newStrTrimmer(m.Status.UserMessage, &out.Status.UserMessage),
		}
	})
}

func (m *AppSessionLLMRequest) TrimToMaxSize(maxSize int) AuditEvent {
	return trimEventToMaxSize(m, maxSize, func(m, out *AppSessionLLMRequest) fieldTrimmer {
		return fieldTrimmers{
			newStrTrimmer(m.Path, &out.Path),
			newStrTrimmer(m.Method, &out.Method),
			newStrTrimmer(m.RequestedModel, &out.RequestedModel),
			newStrTrimmer(m.Model, &out.Model),
			newGenericTrimmer(&m.Status, &out.Status),
		}
	})
}

func (m *AppSessionHTTPRequest) TrimToMaxSize(maxSize int) AuditEvent {
	return trimEventToMaxSize(m, maxSize, func(m, out *AppSessionHTTPRequest) fieldTrimmer {
		return fieldTrimmers{
			newStrTrimmer(m.Method, &out.Method),
			newStrTrimmer(m.Url, &out.Url),
			newStrTrimmer(m.RawQuery, &out.RawQuery),
			newHTTPHeadersTrimmer(m.Headers, &out.Headers),
		}
	})
}

func (m *AppSessionHTTPRequestBodyChunk) TrimToMaxSize(maxSize int) AuditEvent {
	return trimEventToMaxSize(m, maxSize, func(m, out *AppSessionHTTPRequestBodyChunk) fieldTrimmer {
		return newBytesTrimmer(m.Data, &out.Data)
	})
}

func (m *AppSessionHTTPResponse) TrimToMaxSize(maxSize int) AuditEvent {
	return trimEventToMaxSize(m, maxSize, func(m, out *AppSessionHTTPResponse) fieldTrimmer {
		return fieldTrimmers{
			newStrTrimmer(m.StatusText, &out.StatusText),
			newHTTPHeadersTrimmer(m.Headers, &out.Headers),
		}
	})
}

func (m *AppSessionHTTPResponseBodyChunk) TrimToMaxSize(maxSize int) AuditEvent {
	return trimEventToMaxSize(m, maxSize, func(m, out *AppSessionHTTPResponseBodyChunk) fieldTrimmer {
		return newBytesTrimmer(m.Data, &out.Data)
	})
}

func (m *AppSessionRequestDenied) TrimToMaxSize(maxSize int) AuditEvent {
	return trimEventToMaxSize(m, maxSize, func(m, out *AppSessionRequestDenied) fieldTrimmer {
		return fieldTrimmers{
			newStrTrimmer(m.Method, &out.Method),
			newStrTrimmer(m.Path, &out.Path),
			newStrSliceTrimmer(m.EvaluatedRoles, &out.EvaluatedRoles),
			newAppSessionDenyHintsTrimmer(m.Hints, &out.Hints),
		}
	})
}

func (m *AppSessionRequestAllowed) TrimToMaxSize(maxSize int) AuditEvent {
	return trimEventToMaxSize(m, maxSize, func(m, out *AppSessionRequestAllowed) fieldTrimmer {
		return fieldTrimmers{
			newStrTrimmer(m.Method, &out.Method),
			newStrTrimmer(m.Path, &out.Path),
			newStrTrimmer(m.AllowRole, &out.AllowRole),
			newStrTrimmer(m.AllowCode, &out.AllowCode),
			newStrTrimmer(m.AllowReason, &out.AllowReason),
		}
	})
}

func (m *AppAccess) TrimToMaxSize(int) AuditEvent {
	return m
}

func (m *BeamsConfigCreate) TrimToMaxSize(int) AuditEvent {
	return m
}

func (m *BeamsConfigUpdate) TrimToMaxSize(int) AuditEvent {
	return m
}

func (m *BeamsConfigDelete) TrimToMaxSize(int) AuditEvent {
	return m
}

func (m *ClassifierCreate) TrimToMaxSize(_ int) AuditEvent {
	return m
}

func (m *ClassifierUpdate) TrimToMaxSize(_ int) AuditEvent {
	return m
}

func (m *ClassifierDisabled) TrimToMaxSize(_ int) AuditEvent {
	return m
}

func (m *ClassifierEnabled) TrimToMaxSize(_ int) AuditEvent {
	return m
}

func (m *ClassifierDelete) TrimToMaxSize(_ int) AuditEvent {
	return m
}

func (m *ScopedTokenCreate) TrimToMaxSize(maxSize int) AuditEvent {
	return trimEventToMaxSize(m, maxSize, func(m, out *ScopedTokenCreate) fieldTrimmer {
		return fieldTrimmers{
			newStrTrimmer(m.Scope, &out.Scope),
			newStrTrimmer(m.JoinMethod, &out.JoinMethod),
			newStrTrimmer(m.UsageMode, &out.UsageMode),
			newStrSliceTrimmer(m.Roles, &out.Roles),
		}
	})
}

func (m *ScopedTokenUpdate) TrimToMaxSize(maxSize int) AuditEvent {
	return trimEventToMaxSize(m, maxSize, func(m, out *ScopedTokenUpdate) fieldTrimmer {
		return fieldTrimmers{
			newStrTrimmer(m.Scope, &out.Scope),
			newStrTrimmer(m.JoinMethod, &out.JoinMethod),
			newStrTrimmer(m.UsageMode, &out.UsageMode),
			newStrSliceTrimmer(m.Roles, &out.Roles),
		}
	})
}

func (m *ScopedTokenDelete) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

// TrimToMaxSize implements AuditEvent.
func (m *ClassifierMatched) TrimToMaxSize(maxSize int) AuditEvent {
	return trimEventToMaxSize(m, maxSize, func(m, out *ClassifierMatched) fieldTrimmer {
		return fieldTrimmers{
			newStrSliceTrimmer(m.MatchedRules, &out.MatchedRules),
		}
	})
}

func (m *OAuthProxyAuthorize) TrimToMaxSize(maxSize int) AuditEvent {
	return trimEventToMaxSize(m, maxSize, func(m, out *OAuthProxyAuthorize) fieldTrimmer {
		return fieldTrimmers{
			newGenericTrimmer(&m.Status, &out.Status),
			newStrSliceTrimmer(m.GrantedScopes, &out.GrantedScopes),
		}
	})
}

func (m *OAuthProxyRefresh) TrimToMaxSize(maxSize int) AuditEvent {
	return trimEventToMaxSize(m, maxSize, func(m, out *OAuthProxyRefresh) fieldTrimmer {
		return fieldTrimmers{
			newGenericTrimmer(&m.Status, &out.Status),
		}
	})
}

func (m *OAuthProxyAccess) TrimToMaxSize(maxSize int) AuditEvent {
	return m
}

// TrimToMaxSize implements AuditEvent.
func (m *AWSRolesAnywhereCredentialsGenerated) TrimToMaxSize(maxSize int) AuditEvent {
	return trimEventToMaxSize(m, maxSize, func(m, out *AWSRolesAnywhereCredentialsGenerated) fieldTrimmer {
		return fieldTrimmers{
			newStrTrimmer(m.Integration, &out.Integration),
			newStrTrimmer(m.ProfileARN, &out.ProfileARN),
			newStrTrimmer(m.TrustAnchorARN, &out.TrustAnchorARN),
			newGenericTrimmer(&m.Status, &out.Status),
		}
	})
}
