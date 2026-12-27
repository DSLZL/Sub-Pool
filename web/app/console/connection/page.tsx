"use client";

import { glossary, uiCopy } from "@/lib/glossary";
import { Button, Callout, Empty, PageHeader, Tabs } from "@/components/ui";
import { AccountsTab } from "./accounts-tab";
import { CapabilityTab } from "./capability-tab";
import { ConnectionDialogs } from "./connection-dialogs";
import { ConnectionTab } from "./connection-tab";
import { CollectionTab, SettingsTab } from "./settings-tabs";
import { useConnectionConsole } from "./use-connection-console";

export default function ConnectionPage() {
  const view = useConnectionConsole();
  if (!view.isAdmin) return <Empty title="无管理权限" />;

  const { tab, pending, notice, collectionNotice, dismissCollectionNotice, locked, canReload, reload, changeTab } = view;
  return (
    <>
      <PageHeader
        title={uiCopy.connection}
        desc={`配置 ${glossary.sub2api} 连接。`} helpTopic="connection"
        actions={canReload && <Button disabled={!!pending} onClick={reload}>{pending === "read" ? uiCopy.loading : uiCopy.reload}</Button>}
      />
      {collectionNotice && <Callout tone={collectionNotice === "defaults_enabled" ? "ok" : "info"}>
        {collectionNotice === "defaults_enabled"
          ? `首次纳管后已开启定时采集与用量采集，当前间隔分别为 ${view.collection.policy?.interval_seconds ?? "未知"} 秒和 ${view.collection.policy?.usage_interval_seconds ?? "未知"} 秒。`
          : "已有纳管账号，定时采集或用量采集处于关闭状态。可在「采集设置」核对。"}
        {" "}<Button variant="ghost" disabled={locked} onClick={dismissCollectionNotice}>知道了</Button>
      </Callout>}
      {notice && <Callout tone={notice.unknown ? "unk" : "warn"}>{notice.text}</Callout>}
      <Tabs value={tab} onChange={changeTab} disabled={!!pending} tabs={[
        { id: "conn", label: `${glossary.sub2api} 连接` },
        { id: "cap", label: "能力检查" },
        { id: "acc", label: "账号纳管" },
        { id: "job", label: "采集设置" },
        { id: "sys", label: "系统设置" },
      ]} />
      {tab === "conn" && <ConnectionTab view={view.connection} />}
      {tab === "cap" && <CapabilityTab view={view.capability} />}
      {tab === "acc" && <AccountsTab view={view.accounts} />}
      {tab === "job" && <CollectionTab view={view.collection} />}
      {tab === "sys" && <SettingsTab view={view.settings} />}
      <ConnectionDialogs view={view.dialogs} />
    </>
  );
}
