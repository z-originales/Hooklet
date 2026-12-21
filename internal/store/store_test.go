package store

import "testing"

func TestValidTopicName(t *testing.T) {
	tests := []struct {
		name  string
		topic string
		want  bool
	}{
		{"exact topic", "orders.created", true},
		{"single segment with dash", "stripe-payments", true},
		{"upper case, digits and underscore", "Orders_v2.EU", true},
		{"single level wildcard", "orders.*", true},
		{"multi level wildcard", "orders.**", true},
		{"leading wildcard", "*.created", true},
		{"star alone", "*", true},
		{"double star alone", "**", true},
		{"empty", "", false},
		{"empty segment", "orders..created", false},
		{"leading dot", ".orders", false},
		{"trailing dot", "orders.", false},
		{"amqp hash segment", "orders.#", false},
		{"amqp hash alone", "#", false},
		{"space", "orders created", false},
		{"triple star", "orders.***", false},
		{"star inside segment", "orders*", false},
		{"slash", "orders/created", false},
		{"non ascii", "commandes.créées", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ValidTopicName(tt.topic); got != tt.want {
				t.Errorf("ValidTopicName(%q) = %v, want %v", tt.topic, got, tt.want)
			}
		})
	}
}

func TestMatchTopic(t *testing.T) {
	tests := []struct {
		name      string
		pattern   string
		topicName string
		want      bool
	}{
		{"exact match", "orders.created", "orders.created", true},
		{"exact mismatch", "orders.created", "orders.updated", false},
		{"double star matches everything", "**", "orders.eu.created", true},
		{"star matches one level", "orders.*", "orders.created", true},
		{"star does not match two levels", "orders.*", "orders.eu.created", false},
		{"star does not match zero levels", "orders.*", "orders", false},
		{"leading star", "*.created", "payments.created", true},
		{"leading star wrong suffix", "*.created", "payments.updated", false},
		{"prefix double star one level", "orders.**", "orders.created", true},
		{"prefix double star many levels", "orders.**", "orders.eu.paris.created", true},
		{"prefix double star zero levels", "orders.**", "orders", true},
		{"prefix double star other prefix", "orders.**", "payments.created", false},
		{"middle double star", "orders.**.created", "orders.eu.paris.created", true},
		// MatchTopic treats "#" as a literal segment; ValidTopicName keeps it out.
		{"star matches literal hash", "orders.*", "orders.#", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := MatchTopic(tt.pattern, tt.topicName); got != tt.want {
				t.Errorf("MatchTopic(%q, %q) = %v, want %v", tt.pattern, tt.topicName, got, tt.want)
			}
		})
	}
}

func TestTopicIsAllowed(t *testing.T) {
	tests := []struct {
		name      string
		requested string
		allowed   string
		want      bool
	}{
		{"double star allows everything", "orders.eu.created", "**", true},
		{"identical pattern", "orders.*", "orders.*", true},
		{"exact topic in pattern", "orders.created", "orders.*", true},
		{"exact topic too deep", "orders.eu.created", "orders.*", false},
		{"exact topic other prefix", "payments.created", "orders.*", false},
		{"exact topic not subscribed", "orders.updated", "orders.created", false},
		{"star within double star", "orders.*", "orders.**", true},
		{"deeper star within double star", "orders.eu.*", "orders.**", true},
		{"double star wider than star", "orders.**", "orders.*", false},
		{"pattern other prefix", "payments.*", "orders.**", false},
		{"star does not cover star pattern", "*.created", "*", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := TopicIsAllowed(tt.requested, tt.allowed); got != tt.want {
				t.Errorf("TopicIsAllowed(%q, %q) = %v, want %v", tt.requested, tt.allowed, got, tt.want)
			}
		})
	}
}
