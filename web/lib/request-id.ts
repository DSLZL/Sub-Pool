export const requestIdHeader = "X-Request-ID";
export const contractMismatchMessage = "前后端版本不一致，请检查部署。";

// 128 random bits as unpadded base64url: the idempotency key format every write API accepts.
export function randomRequestID() {
  return btoa(String.fromCharCode(...crypto.getRandomValues(new Uint8Array(16)))).replaceAll("+", "-").replaceAll("/", "_").replaceAll("=", "");
}

export function validRequestId(value: string | null) {
  return value?.length === 32 && /^[0-9a-f]+$/.test(value) ? value : null;
}

export function appendRequestId(message: string, id: string | null) {
  return id ? `${message} 请求编号 ${id}` : message;
}

export function requestFailureText(error: unknown, message: string) {
  const source = error instanceof Error ? error.message : typeof error === "string" ? error : "";
  const id = / 请求编号 ([0-9a-f]{32})$/.exec(source)?.[1];
  const hint = id && source.startsWith(contractMismatchMessage) && !message.startsWith(contractMismatchMessage) ? contractMismatchMessage : "";
  return appendRequestId(hint + message, id ?? null);
}

// A lost reply (status 0) gets the caller's wording plus its request ID; a server answer keeps the server's text.
export function failureText(failure: { status: number; text: string }, unknown: string) {
  return failure.status === 0 ? requestFailureText(failure.text, unknown) : failure.text;
}
