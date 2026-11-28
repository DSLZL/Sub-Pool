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

export function createAuthClient(origin: string, fetcher: typeof fetch = fetch) {
  return createClient(authContract, origin, fetcher);
}

export function createHelpClient(origin: string, fetcher: typeof fetch = fetch) {
  return createClient(helpContract, origin, fetcher);
}

export function createDemoClient(origin: string, fetcher: typeof fetch = fetch) {
  return createClient(demoContract, origin, (request, init) => {
    const source = new Request(request, init);
    const headers = new Headers(source.headers);
    headers.delete("cookie"); headers.delete("authorization");
    return fetcher(new Request(source, { headers }), { credentials: "omit", redirect: "error", cache: "no-store" });
  });
}

export function createBackupsClient(origin: string, fetcher: typeof fetch = fetch) {
  return createClient(backupsContract, origin, fetcher);
}

export function createUsersClient(origin: string, fetcher: typeof fetch = fetch) {
  return createClient(usersContract, origin, fetcher);
}

export function createConnectionClient(origin: string, fetcher: typeof fetch = fetch) {
  return createClient(connectionContract, origin, fetcher);
}

export function createOverviewClient(origin: string, fetcher: typeof fetch = fetch) {
  return createClient(overviewContract, origin, fetcher);
}

export function createAccountsClient(origin: string, fetcher: typeof fetch = fetch) {
  return createClient(accountsContract, origin, fetcher);
}

export function createSecurityClient(origin: string, fetcher: typeof fetch = fetch) {
  return createClient(securityContract, origin, fetcher);
}

export function createMonitoringClient(origin: string, fetcher: typeof fetch = fetch) {
  return createClient(monitoringContract, origin, fetcher);
}

export function createUsageClient(origin: string, fetcher: typeof fetch = fetch) {
  return createClient(usageContract, origin, fetcher);
}

export function createParticipantsClient(origin: string, fetcher: typeof fetch = fetch) {
  return createClient(participantsContract, origin, fetcher);
}

export function createPoolsClient(origin: string, fetcher: typeof fetch = fetch) {
  return createClient(poolsContract, origin, fetcher);
}

export function createObservationsClient(origin: string, fetcher: typeof fetch = fetch) {
  return createClient(observationsContract, origin, fetcher);
}

export function createEstimatesClient(origin: string, fetcher: typeof fetch = fetch) {
  return createClient(estimatesContract, origin, fetcher);
}

export function createWalletsClient(origin: string, fetcher: typeof fetch = fetch) {
  return createClient(walletsContract, origin, fetcher);
}

export function createWalletApplicationsClient(origin: string, fetcher: typeof fetch = fetch) {
  return createClient(walletApplicationsContract, origin, fetcher);
}

export function createNotificationsClient(origin: string, fetcher: typeof fetch = fetch) {
  return createClient(notificationsContract, origin, fetcher);
}

export function createTemporaryClient(origin: string, fetcher: typeof fetch = fetch) {
  return createClient(temporaryContract, origin, fetcher);
}

export function createPricingClient(origin: string, fetcher: typeof fetch = fetch) {
  return createClient(pricingContract, origin, fetcher);
}

export function createDispatchClient(origin: string, fetcher: typeof fetch = fetch) {
  return createClient(dispatchContract, origin, fetcher);
}

export function createAPIKeysClient(origin: string, fetcher: typeof fetch = fetch) {
  return createClient(apiKeysContract, origin, fetcher);
}

export function createMaintenanceClient(origin: string, fetcher: typeof fetch = fetch) {
  return createClient(maintenanceContract, origin, fetcher);
}
