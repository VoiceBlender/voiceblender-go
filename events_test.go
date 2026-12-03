package voiceblender

import "testing"

func TestParseEvent_LegRingingSIPCallID(t *testing.T) {
	ev, err := ParseEvent([]byte(`{"type":"leg.ringing","leg_id":"l1","leg_type":"sip_inbound","sip_call_id":"abc@host"}`))
	if err != nil {
		t.Fatal(err)
	}
	e, ok := ev.(*LegRingingEvent)
	if !ok {
		t.Fatalf("got %T, want *LegRingingEvent", ev)
	}
	if e.SIPCallID != "abc@host" {
		t.Errorf("SIPCallID = %q", e.SIPCallID)
	}
}

func TestParseEvent_LegDisconnected(t *testing.T) {
	ev, err := ParseEvent([]byte(`{"type":"leg.disconnected","leg_id":"l1","sip_call_id":"l1",
		"cdr":{"reason":"remote_bye","duration_total":3,"duration_answered":2},
		"quality":{"mos_score":4.2,"rtp_packets_received":10,"rtp_packets_lost":0,"rtp_jitter_ms":1,
			"outbound":{"rtp_packets_sent":9,"rtp_packets_lost":1,"rtp_jitter_ms":2,"rtt_ms":40}}}`))
	if err != nil {
		t.Fatal(err)
	}
	e, ok := ev.(*LegDisconnectedEvent)
	if !ok {
		t.Fatalf("got %T, want *LegDisconnectedEvent", ev)
	}
	if e.SIPCallID != "l1" || e.Cdr.Reason != "remote_bye" {
		t.Errorf("SIPCallID=%q reason=%q", e.SIPCallID, e.Cdr.Reason)
	}
	if e.Quality == nil || e.Quality.Outbound == nil || e.Quality.Outbound.RTTMs != 40 {
		t.Fatalf("quality = %+v, want outbound rtt 40", e.Quality)
	}
}

func TestParseEvent_LegDisconnectedNullQuality(t *testing.T) {
	ev, err := ParseEvent([]byte(`{"type":"leg.disconnected","leg_id":"l1","cdr":{"reason":"caller_cancel"},"quality":null}`))
	if err != nil {
		t.Fatal(err)
	}
	if e := ev.(*LegDisconnectedEvent); e.Quality != nil {
		t.Errorf("Quality = %+v, want nil", e.Quality)
	}
}

func TestParseEvent_InstanceStatusChanged(t *testing.T) {
	ev, err := ParseEvent([]byte(`{"type":"instance.status_changed","from":"ready","to":"draining","legs":3,"drain_source":"api"}`))
	if err != nil {
		t.Fatal(err)
	}
	e, ok := ev.(*InstanceStatusChangedEvent)
	if !ok {
		t.Fatalf("got %T, want *InstanceStatusChangedEvent", ev)
	}
	if e.From != "ready" || e.To != "draining" || e.Legs != 3 || e.DrainSource != "api" {
		t.Errorf("event = %+v", e)
	}
}
