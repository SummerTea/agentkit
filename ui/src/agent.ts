import { HttpAgent, type HttpAgentConfig, type RunAgentInput } from "@ag-ui/client";

/**
 * DynamicHttpAgent injects fresh Bearer tokens (from the postMessage bridge),
 * same-origin cookies, and host pageContext on every AG-UI request without
 * recreating the underlying HttpAgent instance.
 */
export class DynamicHttpAgent extends HttpAgent {
  private readonly getAuthToken: () => string | null;
  private readonly getHostContext: () => Record<string, unknown>;

  constructor(
    config: HttpAgentConfig,
    getAuthToken: () => string | null,
    getHostContext: () => Record<string, unknown>,
  ) {
    super(config);
    this.getAuthToken = getAuthToken;
    this.getHostContext = getHostContext;
  }

  protected override requestInit(input: RunAgentInput): RequestInit {
    const token = this.getAuthToken();
    const hostContext = this.getHostContext();

    const existingContext = Array.isArray(input.context) ? input.context : [];
    const nextContext =
      Object.keys(hostContext).length > 0
        ? [
            ...existingContext.filter((c) => c.description !== "hostContext"),
            { description: "hostContext", value: JSON.stringify(hostContext) },
          ]
        : existingContext;

    const mergedInput: RunAgentInput = {
      ...input,
      context: nextContext,
      forwardedProps: {
        ...(input.forwardedProps && typeof input.forwardedProps === "object"
          ? (input.forwardedProps as Record<string, unknown>)
          : {}),
        ...(Object.keys(hostContext).length > 0 ? { pageContext: hostContext } : {}),
      },
    };

    const headers: Record<string, string> = {
      ...this.headers,
      "Content-Type": "application/json",
      Accept: "text/event-stream",
    };
    if (token) {
      headers.Authorization = `Bearer ${token}`;
    }

    return {
      method: "POST",
      credentials: "same-origin",
      headers,
      body: JSON.stringify(mergedInput),
      signal: this.abortController.signal,
    };
  }
}
