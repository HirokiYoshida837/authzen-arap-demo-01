// Package problem は ARAP のエラー（ARAP §9）を gRPC のエラーとして表す。
//
// gRPC のエラーに google.rpc.ErrorInfo を付けて、ARAP のエラーコードと HTTP ステータスを運ぶ。
// gateway のエラーハンドラ（internal/pdp/httpx）が application/problem+json に変換する。
package problem

import (
	"net/http"
	"strconv"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Domain は ARAP のエラーであることを示す ErrorInfo.domain。
const Domain = "access-request.authzen.openid.net"

// TypePrefix は problem+json の type の接頭辞（ARAP §9）。
const TypePrefix = "urn:openid:authzen:access-request:error:"

// ARAP のエラーコード（ARAP §9）
const (
	NotRequestable       = "not_requestable"
	ExpiredDenial        = "expired_denial"
	InvalidDenialBinding = "invalid_denial_binding"
	DuplicateRequest     = "duplicate_request"
	UnknownTask          = "unknown_task"
	TaskExpired          = "task_expired"
	InvalidTaskState     = "invalid_task_state"
)

var httpStatus = map[string]int{
	NotRequestable:       http.StatusBadRequest,
	ExpiredDenial:        http.StatusGone,
	InvalidDenialBinding: http.StatusBadRequest,
	DuplicateRequest:     http.StatusConflict,
	UnknownTask:          http.StatusNotFound,
	TaskExpired:          http.StatusGone,
	InvalidTaskState:     http.StatusConflict,
}

var grpcCode = map[string]codes.Code{
	NotRequestable:       codes.InvalidArgument,
	ExpiredDenial:        codes.FailedPrecondition,
	InvalidDenialBinding: codes.InvalidArgument,
	DuplicateRequest:     codes.AlreadyExists,
	UnknownTask:          codes.NotFound,
	TaskExpired:          codes.NotFound,
	InvalidTaskState:     codes.FailedPrecondition,
}

// New は ARAP のエラーコードを持つ gRPC のエラーを返す。
func New(code, detail string) error {
	st := status.New(grpcCode[code], detail)
	st, err := st.WithDetails(&errdetails.ErrorInfo{
		Reason: code,
		Domain: Domain,
		Metadata: map[string]string{
			"http_status": strconv.Itoa(httpStatus[code]),
		},
	})
	if err != nil {
		return status.Error(codes.Internal, err.Error())
	}
	return st.Err()
}

// From は gRPC のエラーから ARAP のエラーコードと HTTP ステータスを取り出す。
// ARAP のエラーでなければ ok は false。
func From(st *status.Status) (code string, httpStatusCode int, ok bool) {
	for _, d := range st.Details() {
		info, isInfo := d.(*errdetails.ErrorInfo)
		if !isInfo || info.GetDomain() != Domain {
			continue
		}
		n, err := strconv.Atoi(info.GetMetadata()["http_status"])
		if err != nil {
			n = http.StatusBadRequest
		}
		return info.GetReason(), n, true
	}
	return "", 0, false
}
