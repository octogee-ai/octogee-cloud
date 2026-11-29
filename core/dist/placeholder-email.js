export const DEFAULT_PLACEHOLDER_EMAIL_DOMAIN = "users.invalid";
const DOMAIN_SLOT = Symbol.for("platform.placeholderEmailDomain");
const DOMAIN_LABEL = "[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?";
const DOMAIN_NAME = new RegExp(`^${DOMAIN_LABEL}(?:\\.${DOMAIN_LABEL})+$`);
export function installPlaceholderEmailDomain(domain) {
    if (!DOMAIN_NAME.test(domain))
        throw new Error(`not a placeholder email domain: ${JSON.stringify(domain)}`);
    globalThis[DOMAIN_SLOT] = domain;
}
function envPlaceholderEmailDomain() {
    const raw = process.env.OCTOGEE_PLACEHOLDER_EMAIL_DOMAIN?.trim()
        || process.env.PLACEHOLDER_EMAIL_DOMAIN?.trim();
    if (!raw)
        return undefined;
    if (!DOMAIN_NAME.test(raw))
        throw new Error(`not a placeholder email domain: ${JSON.stringify(raw)}`);
    return raw;
}
function placeholderEmailDomain() {
    return globalThis[DOMAIN_SLOT]
        ?? envPlaceholderEmailDomain()
        ?? DEFAULT_PLACEHOLDER_EMAIL_DOMAIN;
}
export function placeholderEmail(localPart) {
    return `${localPart}@${placeholderEmailDomain()}`;
}
export function isPlaceholderEmail(email) {
    return email.endsWith(`@${placeholderEmailDomain()}`);
}
