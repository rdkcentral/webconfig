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
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/IBM/sarama"
	"github.com/rdkcentral/webconfig/common"
	"github.com/rdkcentral/webconfig/db"
	wchttp "github.com/rdkcentral/webconfig/http"
	"github.com/rdkcentral/webconfig/util"
	log "github.com/sirupsen/logrus"
	"go.uber.org/ratelimit"
)

// Consumer represents a Sarama consumer group consumer
type Consumer struct {
	*wchttp.WebconfigServer
	Ready                      chan bool
	ratelimitMessagesPerSecond int
	appName                    string
	clusterName                string
	offsetEnum                 int64
	topicPartitionsMap         map[string][]int32
}

func addKafkaEventLogFields(fields log.Fields, eventName, rptHeaderValue string) {
	if eventName != "webpa-state" {
		fields["event_name"] = eventName
	}
	if rptHeaderValue != "" {
		fields["rpt"] = rptHeaderValue
	}
}

const maxKafkaMessageLogPayloadBytes = 4096

func boundedKafkaMessage(payload []byte) (string, bool) {
	maxRawBytes := (maxKafkaMessageLogPayloadBytes / 4) * 3
	truncated := len(payload) > maxRawBytes
	if truncated {
		payload = payload[:maxRawBytes]
	}
	return base64.StdEncoding.EncodeToString(payload), truncated
}

func shouldLogConsumerSuccess(producerEnabled bool, message *common.EventMessage, loggingMode string) bool {
	return !producerEnabled || message == nil || loggingMode == wchttp.KafkaLoggingModeTwoLine
}

func NewConsumer(s *wchttp.WebconfigServer, ratelimitMessagesPerSecond int, m *common.AppMetrics, clusterName string, offsetEnum int64, topicPartitionsMap map[string][]int32) *Consumer {
	return &Consumer{
		WebconfigServer:            s,
		Ready:                      make(chan bool),
		ratelimitMessagesPerSecond: ratelimitMessagesPerSecond,
		appName:                    s.AppName(),
		clusterName:                clusterName,
		offsetEnum:                 offsetEnum,
		topicPartitionsMap:         topicPartitionsMap,
	}
}

// Setup is run at the beginning of a new session, before ConsumeClaim
func (c *Consumer) Setup(session sarama.ConsumerGroupSession) error {
	// Mark the consumer as ready
	if c.topicPartitionsMap != nil {
		for topic, partitions := range c.topicPartitionsMap {
			for _, p := range partitions {
				session.ResetOffset(topic, p, c.offsetEnum, "")
			}
		}
	}
	close(c.Ready)
	return nil
}

// Cleanup is run at the end of a session, once all ConsumeClaim goroutines have exited
func (c *Consumer) Cleanup(sarama.ConsumerGroupSession) error {
	return nil
}

// isSubdocAlreadySuccess reports whether the subdoc targeted by a success notification is already
// in the success (Deployed) state at the same version. It must run before db.UpdateDocumentState,
// which changes that state. Lookup errors return false so UpdateDocumentState reports them as before.
func (c *Consumer) isSubdocAlreadySuccess(cpeMac string, m *common.EventMessage) bool {
	if len(m.Reports) > 0 || m.HttpStatusCode != nil || m.Namespace == nil || m.ApplicationStatus == nil {
		return false
	}
	if *m.ApplicationStatus != "success" {
		return false
	}
	subdoc, err := c.GetSubDocument(cpeMac, *m.Namespace)
	if err != nil {
		return false
	}
	// same version rule as db.UpdateDocumentState, which skips the update on a version mismatch
	if subdoc.Version() != nil && m.Version != nil && *subdoc.Version() != *m.Version {
		return false
	}
	return subdoc.State() != nil && *subdoc.State() == common.Deployed
}

// handleNotification also returns whether the notification's subdoc was already success before this update
func (c *Consumer) handleNotification(kafkaKey string, bbytes []byte, fields log.Fields) (*common.EventMessage, []string, bool, error) {
	var m common.EventMessage
	err := json.Unmarshal(bbytes, &m)
	if err != nil {
		return nil, nil, false, common.NewError(err)
	}

	fields["body"] = m
	cpeMac, err := m.Validate(true)
	if err != nil {
		return nil, nil, false, common.NewError(err)
	}

	// bind the body-claimed device identity to the broker-assigned message key
	// an empty key means the broker sent no routing identity; reject to prevent spoofing
	keyMac := strings.ToUpper(strings.TrimPrefix(kafkaKey, "mac:"))
	if len(keyMac) == 0 {
		return nil, nil, false, common.NewError(fmt.Errorf("device_id %v missing kafka key", cpeMac))
	}
	if keyMac != cpeMac {
		return nil, nil, false, common.NewError(fmt.Errorf("device_id %v does not match kafka key %v", cpeMac, keyMac))
	}

	if m.ErrorDetails != nil && *m.ErrorDetails == "max_retry_reached" {
		return &m, nil, false, nil
	}

	fields["cpemac"] = cpeMac
	fields["cpe_mac"] = cpeMac
	alreadySuccess := c.isSubdocAlreadySuccess(cpeMac, &m)
	// a duplicate success needs no write, except telemetry whose expiry is refreshed on every success
	if alreadySuccess && !(*m.Namespace == "telemetry" && c.SupplementaryPrecookEnabled() && c.SupplementaryPrecookStateTTLDays() > 0) {
		return &m, nil, true, nil
	}
	updatedSubdocIds, err := db.UpdateDocumentState(c.DatabaseClient, cpeMac, &m, fields)
	if err != nil {
		// NOTE return the *eventMessage
		return &m, updatedSubdocIds, false, common.NewError(err)
	}
	return &m, updatedSubdocIds, alreadySuccess, nil
}

// NOTE we choose to return an EventMessage object just to pass along the metricsAgent
func (c *Consumer) handleGetMessage(kafkaKey string, inbytes []byte, fields log.Fields) (*common.EventMessage, error) {
	rHeader, _ := util.ParseHttp(inbytes)
	params := rHeader.Get(common.HeaderDocName)
	cpeMac := rHeader.Get(common.HeaderDeviceId)
	if len(cpeMac) == 0 {
		cpeMac = rHeader.Get("Mac")
	}
	cpeMac = strings.ToUpper(cpeMac)
	rHeader.Set(common.HeaderDeviceId, cpeMac)

	// bind the body-claimed device identity to the broker-assigned message key
	// an empty key means the broker sent no routing identity; reject to prevent spoofing
	keyMac := strings.ToUpper(strings.TrimPrefix(kafkaKey, "mac:"))
	if len(keyMac) == 0 {
		return nil, common.NewError(fmt.Errorf("device_id %v missing kafka key", cpeMac))
	}
	if keyMac != cpeMac {
		return nil, common.NewError(fmt.Errorf("device_id %v does not match kafka key %v", cpeMac, keyMac))
	}

	fields["cpemac"] = cpeMac
	fields["cpe_mac"] = cpeMac
	if len(params) > 0 {
		fields["path"] = fmt.Sprintf("/api/v1/device/%v/config?group_id=%v", cpeMac, params)
	} else {
		fields["path"] = fmt.Sprintf("/api/v1/device/%v/config", cpeMac)
	}

	var m common.EventMessage
	if x := rHeader.Get(common.HeaderMetricsAgent); len(x) > 0 {
		fields["metrics_agent"] = x
		m.MetricsAgent = &x
	}
	var transactionId string
	if x := rHeader.Get("Transaction-ID"); len(x) > 0 {
		fields["transaction_id"] = x
		fields["trace_id"] = x
		transactionId = x
	}

	// remote sensitive headers
	logHeaders := rHeader.Clone()
	logHeaders.Del("Authorization")
	d := make(util.Dict)
	d.Update(logHeaders)
	fields["header"] = d
	log.WithFields(fields).Info("request starts")

	// handle empty schema version header
	if x := rHeader.Get(common.HeaderSchemaVersion); len(x) == 0 {
		rHeader.Set(common.HeaderSchemaVersion, "none")
	}

	status, respHeader, respBytes, err := wchttp.BuildWebconfigResponse(c.WebconfigServer, rHeader, common.RouteMqtt, fields)
	if err != nil && respBytes == nil {
		respBytes = []byte(err.Error())
	}

	fields["status"] = status
	if len(transactionId) > 0 {
		respHeader.Set("Transaction-ID", transactionId)
	}

	mqttBytes := common.BuildPayloadAsHttp(status, respHeader, respBytes)
	_, err = c.PostMqtt(cpeMac, mqttBytes, fields)
	if err != nil {
		return &m, common.NewError(err)
	}
	return &m, nil
}

// ConsumeClaim must start a consumer loop of ConsumerGroupClaim's Messages().
func (c *Consumer) ConsumeClaim(session sarama.ConsumerGroupSession, claim sarama.ConsumerGroupClaim) error {
	// NOTE:
	// Do not move the code below to a goroutine.
	// The `ConsumeClaim` itself is called within a goroutine, see:
	// https://github.com/IBM/sarama/blob/master/consumer_group.go#L27-L29
	rl := ratelimit.New(c.ratelimitMessagesPerSecond, ratelimit.WithoutSlack) // per second, no slack.

	for {
		rl.Take()
		select {
		case message := <-claim.Messages():
			if message == nil {
				break
			}

			lag := int(time.Since(message.Timestamp).Nanoseconds() / 1000000)
			start := time.Now()
			auditId := util.GetAuditId()

			kafkaKey := string(message.Key)
			messageLength := len(message.Value)
			fields := log.Fields{
				"logger":          "kafka",
				"kafka_operation": "consumer_process",
				"app_name":        c.AppName(),
				"kafka_lag":       lag,
				"kafka_key":       kafkaKey,
				"topic":           message.Topic,
				"audit_id":        auditId,
				"cluster_name":    c.ClusterName(),
				"kafka_partition": message.Partition,
				"kafka_offset":    message.Offset,
				"message_length":  messageLength,
			}

			var err error
			logMessage := "discarded"
			var m *common.EventMessage
			var updatedSubdocIds []string
			var alreadySuccess bool

			eventName, rptHeaderValue := getEventName(message)
			switch eventName {
			case "mqtt-get":
				m, err = c.handleGetMessage(kafkaKey, message.Value, fields)
				logMessage = "Request Finished"
			case "mqtt-state":
				header, bbytes := util.ParseHttp(message.Value)
				fields["destination"] = header.Get("Destination")
				m, updatedSubdocIds, alreadySuccess, err = c.handleNotification(kafkaKey, bbytes, fields)
				logMessage = "ok"
			case "webpa-state":
				m, updatedSubdocIds, alreadySuccess, err = c.handleNotification(kafkaKey, message.Value, fields)
				logMessage = "ok"
			}

			session.MarkMessage(message, "")
			duration := int(time.Since(start).Nanoseconds() / 1000000)
			fields["duration"] = duration
			addKafkaEventLogFields(fields, eventName, rptHeaderValue)

			forwardMessage := false
			if err != nil {
				if c.IsDbNotFound(err) {
					log.WithFields(fields).Trace("db not found")
				} else if errors.Is(err, common.ErrPending) {
					log.WithFields(fields).Trace("pending")
				} else {
					fields["error"] = err.Error()
					fields["kafka_message"], fields["kafka_message_truncated"] = boundedKafkaMessage(message.Value)
					fields["kafka_message_bytes"] = len(message.Value)
					log.WithFields(fields).Error("errors")
				}
			} else {
				if alreadySuccess {
					log.WithFields(fields).Warn("skip forwarding: subdoc state was already success before this notification")
				} else {
					forwardMessage = true
				}
				if shouldLogConsumerSuccess(c.KafkaProducerEnabled(), m, c.KafkaLoggingMode()) {
					log.WithFields(fields).Info(logMessage)
				}
			}

			// build metrics dimensions and update metrics
			metrics := c.WebconfigServer.Metrics()
			if metrics != nil && m != nil {
				metricsAgent := "default"
				if m.MetricsAgent != nil {
					metricsAgent = *m.MetricsAgent
				}
				// TODO try to read metricsAgent from fields["metrics_agent"]
				metrics.ObserveKafkaLag(eventName, metricsAgent, lag, message.Partition)
				metrics.ObserveKafkaDuration(eventName, metricsAgent, duration)
				status := "success"
				if err != nil {
					status = "fail"
				}
				metrics.CountKafkaEvents(eventName, status, message.Partition)
			}

			if c.KafkaProducerEnabled() && m != nil && forwardMessage {
				fields["kafka_operation"] = "producer_send"
				c.ForwardKafkaMessage(message.Key, m, fields, logMessage)
				if len(m.Reports) == 0 {
					if m.HttpStatusCode != nil && *m.HttpStatusCode == http.StatusNotModified && len(updatedSubdocIds) > 0 {
						// build a root/success message
						applicationStatus := "success"
						for _, subdocId := range updatedSubdocIds {
							em := &common.EventMessage{
								Namespace:         &subdocId,
								ApplicationStatus: &applicationStatus,
								DeviceId:          m.DeviceId,
								TransactionUuid:   m.TransactionUuid,
								Version:           m.Version,
							}
							fields["kafka_operation"] = "state_correction_send"
							c.ForwardKafkaMessage(message.Key, em, fields, logMessage)
						}
					}
				}
			}
		case <-session.Context().Done():
			return nil
		}
	}
}

func (c *Consumer) AppName() string {
	return c.appName
}

func (c *Consumer) ClusterName() string {
	return c.clusterName
}
