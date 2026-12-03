package web

// HTTP handlers for user modification endpoints. The read-only list and
// detail pages are served by the V2 handlers in users_v2_handler.go. This
// file retains only the POST handler and its helpers, which invalidate the
// template cache after an LDAP membership change and redirect the user to
// the V2 detail page.

import (
	"net/url"
	"strings"

	"github.com/gofiber/fiber/v3"
	ldap "github.com/netresearch/simple-ldap-go"
	"github.com/rs/zerolog/log"

	"github.com/lufox-digital/ldap-manager/internal/ldap_cache"
	"github.com/lufox-digital/ldap-manager/internal/web/templates"
)

type userModifyForm struct {
	AddGroup    *string `form:"addgroup"`
	RemoveGroup *string `form:"removegroup"`
}

// userModifyHandler applies an add/remove-group action and redirects back to
// the V2 user detail page. Flash messages from the legacy V1 template have
// been dropped; failures are logged and surfaced via the server log.
//
// Also dispatches to the inline-edit handler (handleUserV2Edit) when the
// form carries a `field` value — keeps a single POST route for /users/* and
// avoids widening the route table for drawer-driven attribute edits.
//
//nolint:dupl // Similar to groupModifyHandler but operates on different entities with different forms
func (a *App) userModifyHandler(c fiber.Ctx) error {
	userDN, err := url.PathUnescape(c.Params("*"))
	if err != nil {
		return handle500(c, err)
	}

	detailURL := "/users/" + url.PathEscape(userDN)

	// Inline-edit dispatch (Phase 2): the drawer `kv-edit` forms POST a
	// whitelisted `field` + `value`. Route before BodyParser so
	// FormValue-only handling is simple and uncoupled.
	if field := c.FormValue("field"); field != "" {
		return a.handleUserV2Edit(c, userDN, field, c.FormValue("value"))
	}

	form := userModifyForm{}
	if err := c.Bind().Body(&form); err != nil {
		return handle500(c, err)
	}

	if form.RemoveGroup == nil && form.AddGroup == nil {
		return c.Redirect().To(detailURL)
	}

	userLDAP, err := a.getUserLDAP(c)
	if err != nil {
		return handle500(c, err)
	}
	defer func() { _ = userLDAP.Close() }()

	var flashErr string
	if err := a.performUserModification(userLDAP, &form, userDN); err != nil {
		log.Warn().Err(err).Str("userDN", userDN).Msg("failed to modify user")
		flashErr = humaniseLDAPError(err)
	} else {
		a.invalidateTemplateCacheOnModification()
	}

	// htmx-driven add/remove (from the drawer tag buttons) expects the
	// refreshed drawer contents back so the tag list can swap in place;
	// a redirect would navigate away from the list/drawer context.
	if c.Get("HX-Request") == "true" {
		viewerDN := GetUserDN(c)

		vm, ok := a.buildUserDrawerVM(userDN, viewerDN)
		if !ok {
			return c.Redirect().To(detailURL)
		}

		vm.CSRFToken = a.GetCSRFToken(c)
		vm.FlashError = flashErr

		c.Set(fiber.HeaderContentType, fiber.MIMETextHTMLCharsetUTF8)

		return templates.UserDrawerFragment(vm).Render(c.Context(), c.Response().BodyWriter())
	}

	return c.Redirect().To(detailURL)
}

// humaniseLDAPError produces a short, user-facing message from an
// LDAP error. We keep the original (verbose) message in the server
// logs — this version is what we paste into the drawer's flash so
// operators can see at a glance why a change didn't stick.
func humaniseLDAPError(err error) string {
	if err == nil {
		return ""
	}

	msg := err.Error()

	switch {
	case strings.Contains(msg, "Insufficient Access Rights"),
		strings.Contains(msg, "Code 50"):
		return "The signed-in account does not have permission to make this change on the directory."
	case strings.Contains(msg, "already exists"),
		strings.Contains(msg, "Code 20"):
		return "That membership is already in place."
	case strings.Contains(msg, "No Such Object"),
		strings.Contains(msg, "Code 32"):
		return "The target entry no longer exists in the directory."
	default:
		return "The directory rejected the change: " + msg
	}
}

// filterUnassignedGroups returns groups the user is not a member of.
func filterUnassignedGroups(allGroups []ldap.Group, user *ldap_cache.FullLDAPUser) []ldap.Group {
	memberGroupDNS := make(map[string]struct{}, len(user.Groups))
	for _, g := range user.Groups {
		memberGroupDNS[g.DN()] = struct{}{}
	}

	result := make([]ldap.Group, 0)

	for _, g := range allGroups {
		if _, isMember := memberGroupDNS[g.DN()]; !isMember {
			result = append(result, g)
		}
	}

	return result
}

// findUserByDN searches for a user by DN in a slice.
func findUserByDN(users []ldap.User, dn string) (*ldap.User, error) {
	for i := range users {
		if users[i].DN() == dn {
			return &users[i], nil
		}
	}

	return nil, ldap.ErrUserNotFound
}

// performUserModification handles the actual LDAP user modification operation.
func (a *App) performUserModification(
	ldapClient *ldap.LDAP, form *userModifyForm, userDN string,
) error {
	if form.AddGroup != nil {
		if err := ldapClient.AddUserToGroup(userDN, *form.AddGroup); err != nil {
			return err
		}

		if a.ldapCache != nil {
			a.ldapCache.OnAddUserToGroup(userDN, *form.AddGroup)
		}
	} else if form.RemoveGroup != nil {
		if err := ldapClient.RemoveUserFromGroup(userDN, *form.RemoveGroup); err != nil {
			return err
		}

		if a.ldapCache != nil {
			a.ldapCache.OnRemoveUserFromGroup(userDN, *form.RemoveGroup)
		}
	}

	return nil
}

// invalidateTemplateCacheOnModification clears the template cache after any modification.
// Membership changes can affect multiple pages, so we clear the entire cache.
func (a *App) invalidateTemplateCacheOnModification() {
	a.templateCache.Clear()
	log.Debug().Msg("Template cache cleared after modification")
}
