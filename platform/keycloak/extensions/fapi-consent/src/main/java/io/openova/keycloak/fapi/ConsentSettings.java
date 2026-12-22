package io.openova.keycloak.fapi;

import java.util.Map;

/**
 * The two settings of the consent step: the base address of the internal authorisation API and
 * the scheme under which that API resolves the signed-in user's name to a customer.
 *
 * <p>Each Organization has its own realm and its own API, so the settings belong to the step's
 * configuration in the realm's flow. The options Keycloak starts with serve a server with one
 * open-banking realm: they apply to a step without a configuration, and never complete one.
 */
public record ConsentSettings(String authzUrl, String identityScheme) {

    /** The name of the address, as an option of the SPI scope and as a key of the step's configuration. */
    public static final String AUTHZ_URL = "authz-url";

    /** The name of the scheme, as an option of the SPI scope and as a key of the step's configuration. */
    public static final String IDENTITY_SCHEME = "identity-scheme";

    /** Blank values count as absent. */
    public ConsentSettings {
        authzUrl = blankToNull(authzUrl);
        identityScheme = blankToNull(identityScheme);
    }

    /** The settings of a step: its configuration in the realm's flow, or the server's when it has none. */
    public static ConsentSettings of(Map<String, String> step, ConsentSettings server) {
        if (step == null || step.isEmpty()) {
            return server;
        }
        return new ConsentSettings(step.get(AUTHZ_URL), step.get(IDENTITY_SCHEME));
    }

    /** Whether both settings are present. */
    public boolean complete() {
        return authzUrl != null && identityScheme != null;
    }

    private static String blankToNull(String s) {
        return s == null || s.isBlank() ? null : s.trim();
    }
}
