package service

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHandleErrorResponseDevinShapeRejectedFailover(t *testing.T) {
	gin.SetMode(gin.TestMode)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/", nil)

	svc := &OpenAIGatewayService{}
	acct := &Account{ID: 101, Platform: PlatformDevin, Type: AccountTypeAPIKey}
	body := []byte(`{"error":{"code":"invalid_argument","message":"There is an issue with this request, please try a different model."}}`)
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(bytes.NewReader(body)),
		Header:     http.Header{},
	}

	_, err := svc.handleErrorResponse(context.Background(), resp, c, acct, nil)
	require.Error(t, err)

	var failoverErr *UpstreamFailoverError
	require.True(t, errors.As(err, &failoverErr), "expect *UpstreamFailoverError, got %T: %v", err, err)
	assert.Equal(t, http.StatusOK, failoverErr.StatusCode)
	assert.True(t, failoverErr.RequestScopedTransient)
	assert.Equal(t, body, failoverErr.ResponseBody)

	// 该分支不得写任何客户端响应：Gin writer 未写状态码、未落任何字节。
	assert.False(t, c.Writer.Written())
	assert.Zero(t, rec.Body.Len())
}

func TestHandleErrorResponseDevinOtherInvalidArgumentStill502(t *testing.T) {
	gin.SetMode(gin.TestMode)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/", nil)

	svc := &OpenAIGatewayService{}
	acct := &Account{ID: 102, Platform: PlatformDevin, Type: AccountTypeAPIKey}
	// 同 code、不同 message：A 卡分类器不应命中，走原 502 写回路径。
	body := []byte(`{"error":{"code":"invalid_argument","message":"There is an issue with this request, please try a different topic."}}`)
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(bytes.NewReader(body)),
		Header:     http.Header{},
	}

	_, err := svc.handleErrorResponse(context.Background(), resp, c, acct, nil)
	require.Error(t, err)

	var failoverErr *UpstreamFailoverError
	assert.False(t, errors.As(err, &failoverErr), "近似文案不得被当作可切号错误")
	assert.Equal(t, http.StatusBadGateway, rec.Code)
	assert.True(t, c.Writer.Written())
}
