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
package db

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/rdkcentral/webconfig/common"
	"github.com/rdkcentral/webconfig/util"
	log "github.com/sirupsen/logrus"
	"gotest.tools/assert"
)

// fakeDuplicateDB implements only the calls reached by UpdateDocumentStateReportDuplicate for a subdoc-report
type fakeDuplicateDB struct {
	DatabaseClient
	subdoc  *common.SubDocument
	precook bool
	ttlDays int
	sets    int
}

func (f *fakeDuplicateDB) GetRootDocumentLabels(string) (prometheus.Labels, error) {
	return prometheus.Labels{}, nil
}

func (f *fakeDuplicateDB) GetSubDocument(_, _ string) (*common.SubDocument, error) {
	return f.subdoc, nil
}

func (f *fakeDuplicateDB) SetSubDocument(_, _ string, _ *common.SubDocument, _ ...interface{}) error {
	f.sets++
	return nil
}

func (f *fakeDuplicateDB) SupplementaryPrecookEnabled() bool { return f.precook }

func (f *fakeDuplicateDB) SupplementaryPrecookStateTTLDays() int { return f.ttlDays }

func TestUpdateDocumentStateReportDuplicate(t *testing.T) {
	deployed := common.Deployed
	v1 := "v1"
	v2 := "v2"
	tests := []struct {
		name            string
		namespace       string
		status          string
		storedVersion   *string
		incomingVersion *string
		precook         bool
		ttlDays         int
		wantDuplicate   bool
		wantSets        int
	}{
		{name: "matching versions are duplicate", namespace: "other", status: "success", storedVersion: &v1, incomingVersion: &v1, wantDuplicate: true, wantSets: 0},
		{name: "stored version nil is not duplicate", namespace: "other", status: "success", storedVersion: nil, incomingVersion: &v1, wantDuplicate: false, wantSets: 1},
		{name: "incoming version nil is not duplicate", namespace: "other", status: "success", storedVersion: &v1, incomingVersion: nil, wantDuplicate: false, wantSets: 1},
		{name: "both versions nil is not duplicate", namespace: "other", status: "success", storedVersion: nil, incomingVersion: nil, wantDuplicate: false, wantSets: 1},
		{name: "version mismatch skips update", namespace: "other", status: "success", storedVersion: &v1, incomingVersion: &v2, wantDuplicate: false, wantSets: 0},
		{name: "failure on deployed subdoc is not duplicate", namespace: "other", status: "failure", storedVersion: &v1, incomingVersion: &v1, wantDuplicate: false, wantSets: 1},
		{name: "duplicate telemetry refreshes expiry", namespace: "telemetry", status: "success", storedVersion: &v1, incomingVersion: &v1, precook: true, ttlDays: 7, wantDuplicate: true, wantSets: 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fakeDB := &fakeDuplicateDB{
				subdoc:  common.NewSubDocument(nil, tc.storedVersion, &deployed, nil, nil, nil),
				precook: tc.precook,
				ttlDays: tc.ttlDays,
			}
			m := &common.EventMessage{ApplicationStatus: &tc.status, Namespace: &tc.namespace, Version: tc.incomingVersion}
			_, duplicate, err := UpdateDocumentStateReportDuplicate(fakeDB, "AABBCCDDEEFF", m, log.Fields{})
			assert.NilError(t, err)
			assert.Equal(t, duplicate, tc.wantDuplicate)
			assert.Equal(t, fakeDB.sets, tc.wantSets)
		})
	}
}

func TestHashRootVersion(t *testing.T) {
	doc := common.NewDocument(nil)
	tt := int(123)

	// if all documents have no payload/version, calculated root should be "0"
	bbytes := []byte{}
	subdoc := common.NewSubDocument(bbytes, nil, nil, &tt, nil, nil)
	doc.SetSubDocument("advsecurity", subdoc)

	bbytes = []byte{}
	subdoc = common.NewSubDocument(bbytes, nil, nil, &tt, nil, nil)
	doc.SetSubDocument("mesh", subdoc)
	root := HashRootVersion(doc.VersionMap())
	assert.Equal(t, root, "0")

	// if some documents have payload/version, the calculated root becomes non "0"
	bbytes = []byte("hello world")
	version := "12345"
	subdoc = common.NewSubDocument(bbytes, &version, nil, &tt, nil, nil)
	doc.SetSubDocument("privatessid", subdoc)
	root = HashRootVersion(doc.VersionMap())
	assert.Assert(t, root != "0")
}

func TestUpdateRootVersion(t *testing.T) {
	doc := common.NewDocument(nil)
	tt := int(123)

	bbytes1 := common.RandomBytes(100, 150)
	v1 := util.GetMurmur3Hash(bbytes1)
	subdoc1 := common.NewSubDocument(bbytes1, &v1, nil, &tt, nil, nil)
	doc.SetSubDocument("advsecurity", subdoc1)

	bbytes2 := common.RandomBytes(100, 150)
	v2 := util.GetMurmur3Hash(bbytes2)
	subdoc2 := common.NewSubDocument(bbytes2, &v2, nil, &tt, nil, nil)
	doc.SetSubDocument("mesh", subdoc2)

	rootVersion := HashRootVersion(doc.VersionMap())
	assert.Assert(t, rootVersion != "0")
	rootDoc := common.NewRootDocument(123, "fw_ver_123", "model_123", "partner_123", "", rootVersion, "", "", "")
	doc.SetRootDocument(rootDoc)

	doc.DeleteSubDocument("mesh")

	RefreshRootDocumentVersion(doc)

	newRootVersion := doc.RootVersion()
	assert.Assert(t, rootVersion != newRootVersion)
}
