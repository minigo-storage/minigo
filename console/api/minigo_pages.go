// Copyright (c) 2026 Minigo contributors.
// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-openapi/runtime"
	"github.com/go-openapi/runtime/middleware"
	objectApi "github.com/minio/console/api/operations/object"
	"github.com/minio/console/models"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/s3utils"
	"github.com/minio/minio-go/v7/pkg/signer"
)

type objectCursor struct {
	Token   string `json:"token,omitempty"`
	Key     string `json:"key,omitempty"`
	Version string `json:"version,omitempty"`
}

type objectPage struct {
	models.ListObjectsResponse
	Next string `json:"next_cursor,omitempty"`
}

// The SDK iterator fetches subsequent pages automatically and hides version
// markers. Issue one signed S3 request to preserve both markers and ordering.
func listObjectPage(params objectApi.ListObjectsParams, session *models.Principal) middleware.Responder {
	page, err := fetchObjectPage(params, session)
	if err != nil {
		e := ErrorWithContext(params.HTTPRequest.Context(), err)
		return objectApi.NewListObjectsDefault(e.Code).WithPayload(e.APIError)
	}
	return middleware.ResponderFunc(func(w http.ResponseWriter, _ runtime.Producer) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(page)
	})
}

func fetchObjectPage(p objectApi.ListObjectsParams, session *models.Principal) (*objectPage, error) {
	ctx := p.HTTPRequest.Context()
	if err := s3utils.CheckValidBucketName(p.BucketName); err != nil {
		return nil, err
	}
	q := p.HTTPRequest.URL.Query()
	versions := p.WithVersions != nil && *p.WithVersions
	exact := q.Get("exact") == "true"
	var cursor objectCursor
	if raw := q.Get("cursor"); raw != "" {
		data, err := base64.RawURLEncoding.DecodeString(raw)
		if err != nil || json.Unmarshal(data, &cursor) != nil || (versions && cursor.Key == "") || (!versions && cursor.Token == "") {
			return nil, errors.New("invalid object cursor")
		}
	}
	limit := 500
	if p.Limit != nil && *p.Limit > 0 {
		limit = min(limit, int(*p.Limit))
	}
	values := url.Values{"max-keys": {strconv.Itoa(limit)}, "encoding-type": {"url"}}
	if p.Prefix != nil {
		values.Set("prefix", *p.Prefix)
	}
	if !exact && (p.Recursive == nil || !*p.Recursive) {
		values.Set("delimiter", "/")
	}
	if versions {
		values.Set("versions", "")
		if cursor.Key != "" {
			values.Set("key-marker", cursor.Key)
		}
		if cursor.Version != "" {
			values.Set("version-id-marker", cursor.Version)
		}
	} else {
		values.Set("list-type", "2")
		if cursor.Token != "" {
			values.Set("continuation-token", cursor.Token)
		}
	}
	ip := getClientIP(p.HTTPRequest)
	c, err := newMinioClient(session, ip)
	if err != nil {
		return nil, err
	}
	endpoint := c.EndpointURL()
	endpoint.Path = "/" + p.BucketName
	endpoint.RawQuery = values.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return nil, err
	}
	if session != nil && session.STSAccessKeyID != "" {
		region := GetMinIORegion()
		if region == "" {
			region, err = c.GetBucketLocation(ctx, p.BucketName)
			if err != nil {
				return nil, err
			}
		}
		req.Header.Set("X-Amz-Content-Sha256", "UNSIGNED-PAYLOAD")
		req = signer.SignV4(*req, session.STSAccessKeyID, session.STSSecretAccessKey, session.STSSessionToken, region)
	}
	resp, err := GetConsoleHTTPClient(ip).Transport.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		s3Err := minio.ErrorResponse{StatusCode: resp.StatusCode, Message: resp.Status}
		_ = xml.NewDecoder(resp.Body).Decode(&s3Err)
		return nil, s3Err
	}
	var result struct {
		EncodingType, NextContinuationToken, NextKeyMarker string
		NextVersionIDMarker                                string `xml:"NextVersionIdMarker"`
		IsTruncated                                        bool
		Entries                                            []struct {
			XMLName xml.Name
			minio.Version
			Prefix string
		} `xml:",any"`
	}
	if err := xml.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, err
	}
	decode := func(s string) (string, error) {
		if result.EncodingType == "url" {
			return url.QueryUnescape(s)
		}
		return s, nil
	}
	page := &objectPage{}
	for _, item := range result.Entries {
		switch item.XMLName.Local {
		case "CommonPrefixes":
			item.Key = item.Prefix
		case "Contents", "Version", "DeleteMarker":
		default:
			continue
		}
		name, err := decode(item.Key)
		if err != nil {
			return nil, err
		}
		// Exact versions precede all longer keys sharing this prefix.
		if exact && name != values.Get("prefix") {
			result.IsTruncated = false
			break
		}
		obj := &models.BucketObject{
			Name:           name,
			VersionID:      item.VersionID,
			IsLatest:       item.IsLatest,
			Size:           item.Size,
			Etag:           strings.Trim(item.ETag, "\""),
			IsDeleteMarker: item.XMLName.Local == "DeleteMarker",
		}
		if !item.LastModified.IsZero() {
			obj.LastModified = item.LastModified.Format(time.RFC3339)
		}
		page.Objects = append(page.Objects, obj)
	}
	page.Total = int64(len(page.Objects))
	if result.IsTruncated {
		next := objectCursor{Token: result.NextContinuationToken}
		if versions {
			next.Key, err = decode(result.NextKeyMarker)
			if err != nil {
				return nil, err
			}
			next.Version = result.NextVersionIDMarker
		}
		if next == cursor || (versions && next.Key == "") || (!versions && next.Token == "") {
			return nil, errors.New("missing or repeated object cursor")
		}
		encoded, err := json.Marshal(next)
		if err != nil {
			return nil, err
		}
		page.Next = base64.RawURLEncoding.EncodeToString(encoded)
	}
	return page, nil
}
