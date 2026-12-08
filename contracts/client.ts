import { createORPCClient } from "@orpc/client";
import type { AnyContractRouter, ContractRouterClient } from "@orpc/contract";
import { RequestValidationPlugin, ResponseValidationPlugin } from "@orpc/contract/plugins";
import type { JsonifiedClient } from "@orpc/openapi-client";
import { OpenAPILink } from "@orpc/openapi-client/fetch";
import { authContract, passwordChangeRequired } from "./auth";
import { usersContract } from "./users";
import { connectionContract } from "./connection";
import { accountsContract } from "./accounts";
import { securityContract } from "./security";
import { monitoringContract } from "./monitoring";
import { usageContract } from "./usage";
import { participantsContract } from "./participants";
import { poolsContract } from "./pools";
import { observationsContract } from "./observations";
import { estimatesContract } from "./estimates";
import { walletsContract } from "./wallets";
import { walletApplicationsContract } from "./wallet-applications";
import { notificationsContract } from "./notifications";
import { temporaryContract } from "./temporary";
import { pricingContract } from "./pricing";
import { dispatchContract } from "./dispatch";
import { apiKeysContract } from "./api-keys";
import { maintenanceContract } from "./maintenance";
import { backupsContract } from "./backups";
import { helpContract } from "./help";
import { demoContract } from "./demo";
import { overviewContract } from "./overview";

const passwordChangeListeners = new Set<(origin: string) => void>();

export function observePasswordChangeRequired(listener: (origin: string) => void) {
  passwordChangeListeners.add(listener);
  return () => { passwordChangeListeners.delete(listener); };
}

function createClient<T extends AnyContractRouter>(contract: T, origin: string, fetcher: typeof fetch) {
  const target = new URL(origin);
  if (target.origin !== origin || target.username || target.password
    || target.protocol !== "https:" && !(target.protocol === "http:" && ["127.0.0.1", "[::1]"].includes(target.hostname))) {
    throw new Error("An exact HTTPS origin or loopback development origin is required");
  }
  const link = new OpenAPILink(contract, {
    url: origin,
    plugins: [new RequestValidationPlugin(contract), new ResponseValidationPlugin(contract)],
    fetch: async (request, init) => {
      if (new URL(request.url).origin !== origin) throw new Error("Unexpected API destination");
      const response = await fetcher(request, { ...init, credentials: "same-origin", redirect: "error", cache: "no-store" });
      if (response.status === 403 && passwordChangeListeners.size > 0) {
        void response.clone().json().then(body => {
          if (!passwordChangeRequired.safeParse(body).success) return;
          for (const listener of passwordChangeListeners) listener(origin);
        }).catch(() => undefined);
      }
      return response;
    },
  });
  const client: JsonifiedClient<ContractRouterClient<T>> = createORPCClient(link);
  return client;
}

// One typed client per contract; tests pass their own fetcher, the console uses the browser fetch.
const bind = <T extends AnyContractRouter>(contract: T) => (origin: string, fetcher: typeof fetch = fetch) => createClient(contract, origin, fetcher);
export const createAuthClient = bind(authContract);
export const createHelpClient = bind(helpContract);
export const createBackupsClient = bind(backupsContract);
export const createUsersClient = bind(usersContract);
export const createConnectionClient = bind(connectionContract);
export const createOverviewClient = bind(overviewContract);
export const createAccountsClient = bind(accountsContract);
export const createSecurityClient = bind(securityContract);
export const createMonitoringClient = bind(monitoringContract);
export const createUsageClient = bind(usageContract);
export const createParticipantsClient = bind(participantsContract);
export const createPoolsClient = bind(poolsContract);
export const createObservationsClient = bind(observationsContract);
export const createEstimatesClient = bind(estimatesContract);
export const createWalletsClient = bind(walletsContract);
export const createWalletApplicationsClient = bind(walletApplicationsContract);
export const createNotificationsClient = bind(notificationsContract);
export const createTemporaryClient = bind(temporaryContract);
export const createPricingClient = bind(pricingContract);
export const createDispatchClient = bind(dispatchContract);
export const createAPIKeysClient = bind(apiKeysContract);
export const createMaintenanceClient = bind(maintenanceContract);

// The demo service is anonymous: never send the console session or any credential to it.
export function createDemoClient(origin: string, fetcher: typeof fetch = fetch) {
  return createClient(demoContract, origin, (request, init) => {
    const source = new Request(request, init);
    const headers = new Headers(source.headers);
    headers.delete("cookie"); headers.delete("authorization");
    return fetcher(new Request(source, { headers }), { credentials: "omit", redirect: "error", cache: "no-store" });
  });
}
