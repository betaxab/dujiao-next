package adminuserhttp

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	userdomain "github.com/dujiao-next/internal/modules/identity/user/domain"
	"github.com/dujiao-next/internal/platform/http/response"
	"github.com/dujiao-next/internal/shared/jsonslice"
	"github.com/gin-gonic/gin"
)

type oauthIdentityUnbinderStub struct {
	googleErr    error
	googleUserID uint
}

func (s *oauthIdentityUnbinderStub) UnbindTelegram(uint) error {
	return nil
}

func (s *oauthIdentityUnbinderStub) UnbindGoogle(userID uint) error {
	s.googleUserID = userID
	return s.googleErr
}

func TestUnbindAdminUserGoogle(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tests := []struct {
		name        string
		id          string
		serviceErr  error
		wantCode    int
		wantMessage string
		wantUserID  uint
	}{
		{name: "success", id: "42", wantCode: response.CodeOK, wantMessage: "success", wantUserID: 42},
		{name: "invalid user id", id: "bad", wantCode: response.CodeBadRequest, wantMessage: "Invalid user ID"},
		{name: "user not found", id: "42", serviceErr: ErrNotFound, wantCode: response.CodeNotFound, wantMessage: "User not found", wantUserID: 42},
		{name: "user disabled", id: "42", serviceErr: ErrUserDisabled, wantCode: response.CodeBadRequest, wantMessage: "Account disabled", wantUserID: 42},
		{name: "google not bound", id: "42", serviceErr: ErrUserOAuthNotBound, wantCode: response.CodeBadRequest, wantMessage: "Current account is not bound to Google", wantUserID: 42},
		{name: "would lock account", id: "42", serviceErr: ErrGoogleUnbindLocked, wantCode: response.CodeBadRequest, wantMessage: "Set a local password or bind another usable login method before unbinding Google", wantUserID: 42},
		{name: "unexpected failure", id: "42", serviceErr: errors.New("database unavailable"), wantCode: response.CodeInternal, wantMessage: "Failed to update user profile", wantUserID: 42},
	}

	for _, item := range tests {
		t.Run(item.name, func(t *testing.T) {
			unbinder := &oauthIdentityUnbinderStub{googleErr: item.serviceErr}
			handler := &AdminHandler{oauthUnbinder: unbinder}
			router := gin.New()
			RegisterAdminRoutes(router.Group("/admin"), handler)
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodDelete, "/admin/users/"+item.id+"/oauth/google", nil)
			request.Header.Set("Accept-Language", "en-US")

			router.ServeHTTP(recorder, request)

			if recorder.Code != http.StatusOK {
				t.Fatalf("http status = %d, want %d", recorder.Code, http.StatusOK)
			}
			var body response.Response
			if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			if body.StatusCode != item.wantCode {
				t.Fatalf("status_code = %d, want %d; body=%s", body.StatusCode, item.wantCode, recorder.Body.String())
			}
			if body.Msg != item.wantMessage {
				t.Fatalf("msg = %q, want %q", body.Msg, item.wantMessage)
			}
			if unbinder.googleUserID != item.wantUserID {
				t.Fatalf("UnbindGoogle userID = %d, want %d", unbinder.googleUserID, item.wantUserID)
			}
		})
	}
}

type userPaymentChannelDirectoryStub struct {
	UserDirectory
	user userdomain.User
}

func (s *userPaymentChannelDirectoryStub) GetByID(id uint) (*userdomain.User, error) {
	if id != s.user.ID {
		return nil, nil
	}
	return &s.user, nil
}

func (s *userPaymentChannelDirectoryStub) UpdatePaymentChannelIDs(_ uint, ids []uint) (bool, error) {
	s.user.PaymentChannelIDs = jsonslice.Uints(ids)
	return true, nil
}

type paymentChannelOptionsStub []PaymentChannelOption

func (s paymentChannelOptionsStub) ListPaymentChannelOptions() ([]PaymentChannelOption, error) {
	return s, nil
}

func TestAdminUserPaymentChannels(t *testing.T) {
	gin.SetMode(gin.TestMode)
	users := &userPaymentChannelDirectoryStub{user: userdomain.User{ID: 42}}
	handler := &AdminHandler{
		users:           users,
		paymentChannels: paymentChannelOptionsStub{{ID: 2, Name: "Card", IsActive: true}, {ID: 5, Name: "Bank"}},
	}
	router := gin.New()
	RegisterAdminRoutes(router.Group("/admin"), handler)
	const path = "/admin/users/42/payment-channels"

	tests := []struct {
		name, method, payload string
		wantCode              int
		wantIDs               []uint
	}{
		{name: "save selection", method: http.MethodPut, payload: `{"payment_channel_ids":[5,2,2]}`, wantCode: response.CodeOK, wantIDs: []uint{2, 5}},
		{name: "load selection", method: http.MethodGet, wantCode: response.CodeOK, wantIDs: []uint{2, 5}},
		{name: "reject unknown channel", method: http.MethodPut, payload: `{"payment_channel_ids":[9]}`, wantCode: response.CodeBadRequest, wantIDs: []uint{2, 5}},
		{name: "reject missing selection", method: http.MethodPut, payload: `{}`, wantCode: response.CodeBadRequest, wantIDs: []uint{2, 5}},
		{name: "allow all on explicit empty list", method: http.MethodPut, payload: `{"payment_channel_ids":[]}`, wantCode: response.CodeOK, wantIDs: []uint{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(tt.method, path, strings.NewReader(tt.payload))
			request.Header.Set("Content-Type", "application/json")
			router.ServeHTTP(recorder, request)

			var body struct {
				StatusCode int                       `json:"status_code"`
				Data       paymentChannelPreferences `json:"data"`
			}
			if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if body.StatusCode != tt.wantCode || !slices.Equal(users.user.PaymentChannelIDs, tt.wantIDs) {
				t.Fatalf("status=%d stored=%v, want %d %v", body.StatusCode, users.user.PaymentChannelIDs, tt.wantCode, tt.wantIDs)
			}
			if tt.wantCode == response.CodeOK && (body.Data.PaymentChannelIDs == nil || !slices.Equal(body.Data.PaymentChannelIDs, tt.wantIDs)) {
				t.Fatalf("returned ids=%v, want %v", body.Data.PaymentChannelIDs, tt.wantIDs)
			}
			if tt.method == http.MethodGet && len(body.Data.Channels) != 2 {
				t.Fatalf("channel options=%v, want two", body.Data.Channels)
			}
		})
	}
}
