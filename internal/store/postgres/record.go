package postgres

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/openshift-hyperfleet/hyperfleet-applier/pkg/desire"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const columns = `management_cluster, type, "group", resource, namespace, name,
	owner, origin_id, target_version, generation, version, status, apply_kube_content, read_kube_content`

type record struct {
	id                             desire.Identity
	owner, originID, targetVersion string
	generation, version            int64
	status                         desire.Status
	applyContent, readContent      json.RawMessage
}

type scanner interface{ Scan(...any) error }

func scanRecord(row scanner) (record, error) {
	var r record
	var name, owner, origin, target, status []byte
	if err := row.Scan(&r.id.ManagementCluster, &r.id.Type, &r.id.Group, &r.id.Resource, &r.id.Namespace, &name,
		&owner, &origin, &target, &r.generation, &r.version, &status, &r.applyContent, &r.readContent); err != nil {
		return record{}, err
	}
	r.id.Name, r.owner, r.originID, r.targetVersion = string(name), string(owner), string(origin), string(target)
	if err := decodeStatus(status, &r.status); err != nil {
		return record{}, fmt.Errorf("decode stored desire status: %w", err)
	}
	return r, nil
}

func (r record) apply() desire.ApplyDesire {
	return desire.ApplyDesire{Identity: r.id, Owner: r.owner, OriginID: r.originID, Generation: r.generation,
		Version: r.version, Spec: desire.ApplySpec{KubeContent: r.applyContent}, Status: r.status}
}

func (r record) deletion() desire.DeleteDesire {
	return desire.DeleteDesire{Identity: r.id, Owner: r.owner, OriginID: r.originID, Generation: r.generation,
		Version: r.version, Status: r.status}
}

func (r record) read() desire.ReadDesire {
	return desire.ReadDesire{Identity: r.id, Owner: r.owner, OriginID: r.originID, TargetVersion: r.targetVersion,
		Generation: r.generation, Version: r.version, Status: desire.ReadStatus{Status: r.status, KubeContent: r.readContent}}
}

// PostgreSQL text (including JSONB strings) cannot encode NUL or invalid UTF-8.
func fitsText(s string) bool { return utf8.ValidString(s) && !strings.ContainsRune(s, 0) }

type conditionString string

type encodedString struct {
	Base64 []byte `json:"base64"`
}

func (s conditionString) MarshalJSON() ([]byte, error) {
	if fitsText(string(s)) {
		return json.Marshal(string(s))
	}
	return json.Marshal(encodedString{Base64: []byte(s)})
}

func (s *conditionString) UnmarshalJSON(data []byte) error {
	if len(data) > 0 && data[0] == '"' {
		return json.Unmarshal(data, (*string)(s))
	}
	var encoded encodedString
	if err := json.Unmarshal(data, &encoded); err != nil {
		return err
	}
	if encoded.Base64 == nil {
		return fmt.Errorf("missing base64 condition string")
	}
	*s = conditionString(encoded.Base64)
	return nil
}

type conditionTime struct{ time.Time }

func (t conditionTime) MarshalJSON() ([]byte, error) {
	utc := t.UTC()
	// An RFC 3339 offset can push the UTC instant outside its four-digit year range.
	if year := utc.Year(); year >= 0 && year <= 9999 {
		return utc.MarshalJSON()
	}
	data, err := utc.MarshalBinary()
	if err != nil {
		return nil, err
	}
	return json.Marshal(encodedString{Base64: data})
}

func (t *conditionTime) UnmarshalJSON(data []byte) error {
	if len(data) > 0 && data[0] == '{' {
		var encoded encodedString
		if err := json.Unmarshal(data, &encoded); err != nil {
			return err
		}
		return t.UnmarshalBinary(encoded.Base64)
	}
	return t.Time.UnmarshalJSON(data)
}

type conditionDoc struct {
	Type               conditionString `json:"type"`
	Status             conditionString `json:"status"`
	Reason             conditionString `json:"reason"`
	Message            conditionString `json:"message"`
	ObservedGeneration int64           `json:"observedGeneration"`
	LastTransitionTime conditionTime   `json:"lastTransitionTime"`
}

type statusDoc struct {
	Conditions []conditionDoc `json:"conditions"`
}

func encodeStatus(s desire.Status) ([]byte, error) {
	var doc statusDoc
	if s.Conditions != nil {
		doc.Conditions = make([]conditionDoc, len(s.Conditions))
	}
	for i, c := range s.Conditions {
		doc.Conditions[i] = conditionDoc{Type: conditionString(c.Type), Status: conditionString(c.Status),
			Reason: conditionString(c.Reason), Message: conditionString(c.Message), ObservedGeneration: c.ObservedGeneration,
			LastTransitionTime: conditionTime{c.LastTransitionTime.Time}}
	}
	return json.Marshal(doc)
}

func decodeStatus(raw []byte, dst *desire.Status) error {
	if raw == nil {
		return nil
	}
	var doc statusDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		return err
	}
	if doc.Conditions != nil {
		dst.Conditions = make([]metav1.Condition, len(doc.Conditions))
	}
	for i, c := range doc.Conditions {
		dst.Conditions[i] = metav1.Condition{Type: string(c.Type), Status: metav1.ConditionStatus(c.Status),
			Reason: string(c.Reason), Message: string(c.Message), ObservedGeneration: c.ObservedGeneration,
			LastTransitionTime: metav1.NewTime(c.LastTransitionTime.Time)}
	}
	return nil
}

// Keep this comparison in sync with Applier's internal speccompare.Equal.
func equalSpec(a, b json.RawMessage) bool {
	if bytes.Equal(a, b) {
		return json.Valid(a)
	}
	decode := func(raw json.RawMessage) (any, bool) {
		if !json.Valid(raw) {
			return nil, false
		}
		var value any
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		err := dec.Decode(&value)
		return value, err == nil
	}
	left, okA := decode(a)
	right, okB := decode(b)
	return okA && okB && reflect.DeepEqual(left, right)
}
