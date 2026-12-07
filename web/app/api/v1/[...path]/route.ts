import { forwardAPI } from "@/lib/api-proxy";

// Every console API path goes through the contract-derived allowlist in lib/api-proxy.ts.
export const GET = forwardAPI;
export const POST = forwardAPI;
