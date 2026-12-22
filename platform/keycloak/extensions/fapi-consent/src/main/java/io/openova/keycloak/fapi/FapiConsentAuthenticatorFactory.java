package io.openova.keycloak.fapi;

import org.keycloak.Config;
import org.keycloak.authentication.Authenticator;
import org.keycloak.authentication.AuthenticatorFactory;
import org.keycloak.models.AuthenticationExecutionModel;
import org.keycloak.models.KeycloakSession;
import org.keycloak.models.KeycloakSessionFactory;
import org.keycloak.provider.ProviderConfigProperty;

import java.util.List;

/**
 * Registers the consent step as the authenticator {@value #ID}.
 *
 * <p>The step takes two settings from its configuration in the realm's flow: {@code authz-url},
 * the base address of the internal authorisation API, and {@code identity-scheme}, the scheme
 * under which the API resolves the signed-in user's name to a customer. A step without a
 * configuration takes them from the options of the same names of the SPI scope. Without both,
 * Keycloak still starts and every other realm works; a login that carries a consent then ends with
 * {@code authorisation-unavailable}.
 */
public final class FapiConsentAuthenticatorFactory implements AuthenticatorFactory {

    /** The provider identifier of the consent step. */
    public static final String ID = "fapi-consent";

    private ConsentSettings server;

    @Override
    public void init(Config.Scope config) {
        server = new ConsentSettings(config.get(ConsentSettings.AUTHZ_URL), config.get(ConsentSettings.IDENTITY_SCHEME));
    }

    @Override
    public Authenticator create(KeycloakSession session) {
        return new FapiConsentAuthenticator(server);
    }

    @Override
    public String getId() {
        return ID;
    }

    @Override
    public String getDisplayType() {
        return "Open-banking consent";
    }

    @Override
    public String getReferenceCategory() {
        return "fapi-consent";
    }

    @Override
    public boolean isConfigurable() {
        return true;
    }

    @Override
    public AuthenticationExecutionModel.Requirement[] getRequirementChoices() {
        return new AuthenticationExecutionModel.Requirement[] {
            AuthenticationExecutionModel.Requirement.REQUIRED,
            AuthenticationExecutionModel.Requirement.DISABLED,
        };
    }

    @Override
    public boolean isUserSetupAllowed() {
        return false;
    }

    @Override
    public String getHelpText() {
        return "Shows the open-banking consent named in the authorisation request and records the customer's decision.";
    }

    @Override
    public List<ProviderConfigProperty> getConfigProperties() {
        return List.of(
                new ProviderConfigProperty(ConsentSettings.AUTHZ_URL, "Authorisation API",
                        "The base address of the open-banking product's internal authorisation API.",
                        ProviderConfigProperty.STRING_TYPE, null),
                new ProviderConfigProperty(ConsentSettings.IDENTITY_SCHEME, "Identity scheme",
                        "The scheme under which the API resolves the user name to a customer.",
                        ProviderConfigProperty.STRING_TYPE, null));
    }

    @Override
    public void postInit(KeycloakSessionFactory factory) {
        // Nothing to do after start.
    }

    @Override
    public void close() {
        // Nothing to release.
    }
}
