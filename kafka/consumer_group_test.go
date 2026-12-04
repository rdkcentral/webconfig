/**
* Copyright 2021 Comcast Cable Communications Management, LLC
*
* Licensed under the Apache License, Version 2.0 (the "License");
* you may not use this file except in compliance with the License.
* You may obtain a copy of the License at
*
* http://www.apache.org/licenses/LICENSE-2.0
*
* Unless required by applicable law or agreed to in writing, software
* distributed under the License is distributed on an "AS IS" BASIS,
* WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
* See the License for the specific language governing permissions and
* limitations under the License.
*
* SPDX-License-Identifier: Apache-2.0
 */
package kafka

import (
	"context"
	"encoding/base64"
	"fmt"
	"testing"
	"time"

	"github.com/IBM/sarama"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/rdkcentral/webconfig/common"
	"github.com/rdkcentral/webconfig/db"
	wchttp "github.com/rdkcentral/webconfig/http"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"gotest.tools/assert"
)

// fakeNotificationDB implements only the db calls reached by ConsumeClaim for subdoc-report notifications
type fakeNotificationDB struct {
	db.DatabaseClient
	subdocs     map[string]*common.SubDocument
	precook     bool
	ttlDays     int
	setCalls    int
	getCalls    int
	setExpiries []*int
}

func (f *fakeNotificationDB) GetRootDocumentLabels(string) (prometheus.Labels, error) {
	return prometheus.Labels{}, nil
}

func (f *fakeNotificationDB) GetSubDocument(_, groupId string) (*common.SubDocument, error) {
	f.getCalls++
	if s, ok := f.subdocs[groupId]; ok {
		return s, nil
	}
	return nil, fmt.Errorf("subdoc %v not found", groupId)
}

func (f *fakeNotificationDB) SetSubDocument(_, _ string, s *common.SubDocument, _ ...interface{}) error {
	f.setCalls++
	f.setExpiries = append(f.setExpiries, s.Expiry())
	return nil
}

func (f *fakeNotificationDB) IsDbNotFound(error) bool { return false }

func (f *fakeNotificationDB) SupplementaryPrecookEnabled() bool { return f.precook }

func (f *fakeNotificationDB) SupplementaryPrecookStateTTLDays() int { return f.ttlDays }

func (f *fakeNotificationDB) Metrics() *common.AppMetrics { return nil }

type fakeAsyncProducer struct {
	sarama.AsyncProducer
	input chan *sarama.ProducerMessage
}

func (p *fakeAsyncProducer) Input() chan<- *sarama.ProducerMessage { return p.input }

type fakeConsumeSession struct {
	sarama.ConsumerGroupSession
	ctx    context.Context
	marked chan struct{}
}

func (s *fakeConsumeSession) Context() context.Context { return s.ctx }

func (s *fakeConsumeSession) MarkMessage(*sarama.ConsumerMessage, string) { s.marked <- struct{}{} }

type fakeConsumeClaim struct {
	sarama.ConsumerGroupClaim
	msgs chan *sarama.ConsumerMessage
}

func (c *fakeConsumeClaim) Messages() <-chan *sarama.ConsumerMessage { return c.msgs }

func TestConsumeClaimSkipForwardWhenSubdocAlreadySuccess(t *testing.T) {
	const mac = "AABBCCDDEEFF"
	deployed := common.Deployed
	failure := common.Failure
	v1 := "v1"
	tests := []struct {
		name          string
		subdocs       map[string]*common.SubDocument
		namespace     string
		version       string
		precook       bool
		ttlDays       int
		wantForwarded int
		wantWarn      bool
		wantSetCalls  int
		wantExpiry    bool
	}{
		{
			name:          "already success is not forwarded",
			subdocs:       map[string]*common.SubDocument{"telemetry": common.NewSubDocument(nil, &v1, &deployed, nil, nil, nil)},
			namespace:     "telemetry",
			version:       "v1",
			wantForwarded: 0,
			wantWarn:      true,
			wantSetCalls:  0,
		},
		{
			name:          "failure state is forwarded",
			subdocs:       map[string]*common.SubDocument{"telemetry": common.NewSubDocument(nil, &v1, &failure, nil, nil, nil)},
			namespace:     "telemetry",
			version:       "v1",
			wantForwarded: 1,
			wantSetCalls:  1,
		},
		{
			name:          "success at a different version is forwarded",
			subdocs:       map[string]*common.SubDocument{"telemetry": common.NewSubDocument(nil, &v1, &deployed, nil, nil, nil)},
			namespace:     "telemetry",
			version:       "v2",
			wantForwarded: 1,
			wantSetCalls:  0,
		},
		{
			name: "success on another namespace does not suppress",
			subdocs: map[string]*common.SubDocument{
				"telemetry": common.NewSubDocument(nil, &v1, &deployed, nil, nil, nil),
				"other":     common.NewSubDocument(nil, &v1, &failure, nil, nil, nil),
			},
			namespace:     "other",
			version:       "v1",
			wantForwarded: 1,
			wantSetCalls:  1,
		},
		{
			name:          "duplicate telemetry still refreshes expiry and is not forwarded",
			subdocs:       map[string]*common.SubDocument{"telemetry": common.NewSubDocument(nil, &v1, &deployed, nil, nil, nil)},
			namespace:     "telemetry",
			version:       "v1",
			precook:       true,
			ttlDays:       7,
			wantForwarded: 0,
			wantWarn:      true,
			wantSetCalls:  1,
			wantExpiry:    true,
		},
		{
			name:          "duplicate non-telemetry is not written or forwarded",
			subdocs:       map[string]*common.SubDocument{"other": common.NewSubDocument(nil, &v1, &deployed, nil, nil, nil)},
			namespace:     "other",
			version:       "v1",
			precook:       true,
			ttlDays:       7,
			wantForwarded: 0,
			wantWarn:      true,
			wantSetCalls:  0,
		},
		{
			name:          "subdoc read failure is not treated as duplicate",
			subdocs:       map[string]*common.SubDocument{},
			namespace:     "other",
			version:       "v1",
			wantForwarded: 0,
			wantSetCalls:  0,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			hook := logtest.NewGlobal()
			defer hook.Reset()

			fakeDB := &fakeNotificationDB{subdocs: tc.subdocs, precook: tc.precook, ttlDays: tc.ttlDays}
			server := &wchttp.WebconfigServer{
				DatabaseClient: fakeDB,
				AsyncProducer:  &fakeAsyncProducer{input: make(chan *sarama.ProducerMessage, 10)},
			}
			server.SetKafkaProducerEnabled(true)
			c := NewConsumer(server, 1000, nil, "cluster", 0, nil)

			ctx, cancel := context.WithCancel(context.Background())
			session := &fakeConsumeSession{ctx: ctx, marked: make(chan struct{}, 1)}
			claim := &fakeConsumeClaim{msgs: make(chan *sarama.ConsumerMessage, 1)}
			done := make(chan error, 1)
			go func() { done <- c.ConsumeClaim(session, claim) }()

			value := fmt.Sprintf(`{"device_id":"mac:%s","namespace":"%s","application_status":"success","version":"%s"}`, mac, tc.namespace, tc.version)
			claim.msgs <- &sarama.ConsumerMessage{Key: []byte("mac:" + mac), Value: []byte(value)}
			<-session.marked // MarkMessage runs after the state update and before the forward decision
			cancel()
			assert.NilError(t, <-done)

			assert.Equal(t, len(server.AsyncProducer.(*fakeAsyncProducer).input), tc.wantForwarded)
			assert.Equal(t, fakeDB.getCalls, 1, "subdoc must be read once per notification")
			assert.Equal(t, fakeDB.setCalls, tc.wantSetCalls)
			if tc.wantExpiry {
				assert.Assert(t, fakeDB.setExpiries[0] != nil)
			}
			warned := false
			for _, e := range hook.AllEntries() {
				if e.Level == log.WarnLevel && e.Message == "skip forwarding: subdoc state was already success before this notification" {
					warned = true
				}
			}
			assert.Equal(t, warned, tc.wantWarn)
		})
	}
}

func TestKafkaSuccessLoggingMode(t *testing.T) {
	message := &common.EventMessage{}
	tests := []struct {
		name            string
		producerEnabled bool
		message         *common.EventMessage
		loggingMode     string
		want            bool
	}{
		{name: "producer disabled", want: true},
		{name: "one line", producerEnabled: true, message: message, loggingMode: wchttp.KafkaLoggingModeOneLine, want: false},
		{name: "two line", producerEnabled: true, message: message, loggingMode: wchttp.KafkaLoggingModeTwoLine, want: true},
		{name: "no message", producerEnabled: true, loggingMode: wchttp.KafkaLoggingModeOneLine, want: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, shouldLogConsumerSuccess(test.producerEnabled, test.message, test.loggingMode), test.want)
		})
	}
}

func TestBoundedKafkaMessage(t *testing.T) {
	payload := make([]byte, maxKafkaMessageLogPayloadBytes+1)
	encoded, truncated := boundedKafkaMessage(payload)
	assert.Assert(t, truncated)
	assert.Equal(t, len(encoded), maxKafkaMessageLogPayloadBytes)
	_, err := base64.StdEncoding.DecodeString(encoded)
	assert.NilError(t, err)

	payload = payload[:(maxKafkaMessageLogPayloadBytes/4)*3]
	encoded, truncated = boundedKafkaMessage(payload)
	assert.Assert(t, !truncated)
	assert.Equal(t, len(encoded), maxKafkaMessageLogPayloadBytes)
}

func TestKafkaEventLogFields(t *testing.T) {
	tests := []struct {
		name      string
		eventName string
		rpt       string
		wantEvent string
		wantRPT   string
		hasEvent  bool
		hasRPT    bool
	}{
		{name: "webpa state default", eventName: "webpa-state"},
		{name: "mqtt get", eventName: "mqtt-get", rpt: "x/fr/webconfig/get", wantEvent: "mqtt-get", wantRPT: "x/fr/webconfig/get", hasEvent: true, hasRPT: true},
		{name: "mqtt state", eventName: "mqtt-state", rpt: "x/fr/webconfig/poke", wantEvent: "mqtt-state", wantRPT: "x/fr/webconfig/poke", hasEvent: true, hasRPT: true},
		{name: "unknown event without rpt", eventName: "unknown-no-rpt", wantEvent: "unknown-no-rpt", hasEvent: true},
		{name: "unknown event with rpt", eventName: "unknown-rpt", rpt: "indigo", wantEvent: "unknown-rpt", wantRPT: "indigo", hasEvent: true, hasRPT: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fields := log.Fields{}
			addKafkaEventLogFields(fields, test.eventName, test.rpt)
			value, hasEvent := fields["event_name"]
			assert.Equal(t, hasEvent, test.hasEvent)
			if test.hasEvent {
				assert.Equal(t, value, test.wantEvent)
			}
			value, hasRPT := fields["rpt"]
			assert.Equal(t, hasRPT, test.hasRPT)
			if test.hasRPT {
				assert.Equal(t, value, test.wantRPT)
			}
		})
	}
}

func TestGetEventName(t *testing.T) {
	// ==== mqtt-get ====
	rheader := &sarama.RecordHeader{
		Key:   []byte("rpt"),
		Value: []byte("x/fr/webconfig/get"),
	}
	headers := []*sarama.RecordHeader{
		rheader,
	}
	m := &sarama.ConsumerMessage{
		Topic:     "topic1",
		Partition: int32(1),
		Key:       []byte("hello"),
		Value:     []byte("world"),
		Offset:    int64(1),
		Timestamp: time.Now(),
		Headers:   headers,
	}
	eventName, rptHeaderValue := getEventName(m)
	assert.Equal(t, eventName, "mqtt-get")
	assert.Equal(t, rptHeaderValue, "x/fr/webconfig/get")

	// ==== mqtt-state ====
	rheader = &sarama.RecordHeader{
		Key:   []byte("rpt"),
		Value: []byte("x/fr/webconfig/poke"),
	}
	headers = []*sarama.RecordHeader{
		rheader,
	}
	m = &sarama.ConsumerMessage{
		Topic:     "topic2",
		Partition: int32(2),
		Key:       []byte("foo"),
		Value:     []byte("bar"),
		Offset:    int64(2),
		Timestamp: time.Now(),
		Headers:   headers,
	}
	eventName, rptHeaderValue = getEventName(m)
	assert.Equal(t, eventName, "mqtt-state")
	assert.Equal(t, rptHeaderValue, "x/fr/webconfig/poke")

	// ==== webpa-state ====
	m = &sarama.ConsumerMessage{
		Topic:     "topic3",
		Partition: int32(3),
		Key:       []byte("red"),
		Value:     []byte("orange"),
		Offset:    int64(3),
		Timestamp: time.Now(),
	}
	eventName, rptHeaderValue = getEventName(m)
	assert.Equal(t, eventName, "webpa-state")
	assert.Equal(t, rptHeaderValue, "")

	// ==== unknown-no-rpt ====
	rheader = &sarama.RecordHeader{
		Key:   []byte("yellow"),
		Value: []byte("green"),
	}
	headers = []*sarama.RecordHeader{
		rheader,
	}
	m = &sarama.ConsumerMessage{
		Topic:     "topic4",
		Partition: int32(4),
		Key:       []byte("blue"),
		Value:     []byte("indigo"),
		Offset:    int64(4),
		Timestamp: time.Now(),
		Headers:   headers,
	}
	eventName, rptHeaderValue = getEventName(m)
	assert.Equal(t, eventName, "unknown-no-rpt")
	assert.Equal(t, rptHeaderValue, "")

	// ==== unknown-rpt ====
	rheader1 := &sarama.RecordHeader{
		Key:   []byte("yellow"),
		Value: []byte("green"),
	}
	rheader2 := &sarama.RecordHeader{
		Key:   []byte("rpt"),
		Value: []byte("indigo"),
	}
	headers = []*sarama.RecordHeader{
		rheader1,
		rheader2,
	}
	m = &sarama.ConsumerMessage{
		Topic:     "topic4",
		Partition: int32(4),
		Key:       []byte("blue"),
		Value:     []byte("indigo"),
		Offset:    int64(4),
		Timestamp: time.Now(),
		Headers:   headers,
	}
	eventName, rptHeaderValue = getEventName(m)
	assert.Equal(t, eventName, "unknown-rpt")
	assert.Equal(t, rptHeaderValue, "indigo")
}
