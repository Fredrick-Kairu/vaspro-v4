// VASPRO's public API for the portal (task 8.6, OQ-43): the types
// openapi-typescript generates from docs/portal/openapi.public_gen.yaml
// (src/schema.d.ts) and a typed fetch client over them.
//
//   const vaspro = createVasproClient("https://api.example.test", () => session.token);
//   const { data, error } = await vaspro.GET("/v1/accounts/tenants/{id}/go-live", { params: { path: { id } } });
//
// Every write takes an Idempotency-Key header: pass it in params.header.
// An error answer is application/problem+json, in `error`.
import createClient, { type Client, type ClientOptions } from "openapi-fetch";
import type { paths } from "./schema";

export type { paths, components, operations } from "./schema";

/** A client for every public operation, typed by path and method. */
export type VasproClient = Client<paths>;

/**
 * createVasproClient sends each call to baseUrl with a bearer token: a
 * dashboard session's for portal operations, or an API client's (the
 * explorer's) for the rest. A function is asked for the token on every
 * call, so a renewed one is picked up.
 */
export function createVasproClient(baseUrl: string, token: string | (() => string), options: Omit<ClientOptions, "baseUrl"> = {}): VasproClient {
  const client = createClient<paths>({ ...options, baseUrl });
  client.use({
    onRequest({ request }) {
      request.headers.set("Authorization", `Bearer ${typeof token === "function" ? token() : token}`);
      return request;
    },
  });
  return client;
}
