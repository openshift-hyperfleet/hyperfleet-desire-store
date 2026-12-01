package postgres

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/openshift-hyperfleet/hyperfleet-applier/pkg/desire"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestStatusJSONRoundTrip(t *testing.T) {
	const timestamp = `"lastTransitionTime":"1970-01-01T00:00:12.000000345Z"`
	for _, status := range []desire.Status{
		{}, {Conditions: []metav1.Condition{}},
		{Conditions: []metav1.Condition{{Type: "Successful", Status: metav1.ConditionTrue, Reason: "text\x00reason",
			Message: "not-utf8\xff", ObservedGeneration: 17, LastTransitionTime: metav1.NewTime(time.Unix(12, 345).UTC())}}},
	} {
		data, err := encodeStatus(status)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), `\u0000`) || strings.Contains(string(data), `\ufffd`) {
			t.Fatalf("unsafe string was not encoded: %s", data)
		}
		if len(status.Conditions) > 0 && !strings.Contains(string(data), `"type":"Successful"`) {
			t.Fatalf("ordinary string was not kept as text: %s", data)
		}
		if len(status.Conditions) > 0 && !strings.Contains(string(data), timestamp) {
			t.Fatalf("ordinary timestamp was not kept as text: %s", data)
		}
		var got desire.Status
		if err := decodeStatus(data, &got); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(status, got) {
			t.Fatalf("got status %#v, want %#v", got, status)
		}
	}
}

func TestStatusRoundTripsTimestampsOutsideUTCYearRange(t *testing.T) {
	for _, input := range []string{"0000-01-01T00:00:00.123456789+01:00", "9999-12-31T23:59:59.123456789-01:00"} {
		t.Run(input, func(t *testing.T) {
			var status desire.Status
			if err := json.Unmarshal([]byte(`{"conditions":[{"lastTransitionTime":"`+input+`"}]}`), &status); err != nil {
				t.Fatal(err)
			}
			data, err := encodeStatus(status)
			if err != nil {
				t.Fatal(err)
			}
			var got desire.Status
			if err := decodeStatus(data, &got); err != nil {
				t.Fatal(err)
			}
			want := status.Conditions[0].LastTransitionTime
			if len(got.Conditions) != 1 || !got.Conditions[0].LastTransitionTime.Equal(&want) {
				t.Fatalf("timestamp did not round-trip: %s", data)
			}
		})
	}
}

func TestSpecComparisonPreservesNumericSpelling(t *testing.T) {
	a := json.RawMessage(`{"x":9007199254740993,"y":1}`)
	for _, tc := range []struct {
		other string
		equal bool
	}{
		{`{ "y" : 1, "x": 9007199254740993 }`, true},
		{`{"x":9007199254740993,"y":1.0}`, false},
		{`{"x":9007199254740992,"y":1}`, false},
		{`{"x":9007199254740993,"y":1} {}`, false},
	} {
		if got := equalSpec(a, json.RawMessage(tc.other)); got != tc.equal {
			t.Errorf("comparison with %s = %v, want %v", tc.other, got, tc.equal)
		}
	}
}

func TestAdvisoryKeyScopes(t *testing.T) {
	id := desire.Identity{ManagementCluster: "mc", Type: desire.TypeApply, Group: "a", Resource: "bc", Name: "n"}
	sibling := id
	sibling.Type = desire.TypeRead
	neighbor := id
	neighbor.Group, neighbor.Resource = "ab", "c"
	if targetKey(id) != targetKey(sibling) || targetKey(id) == targetKey(neighbor) {
		t.Fatal("lock key does not group sibling types and separate distinct targets")
	}
	if targetKey(id) < 0 || partitionKey(id.ManagementCluster) >= 0 {
		t.Fatal("partition and target keys overlap")
	}
}
