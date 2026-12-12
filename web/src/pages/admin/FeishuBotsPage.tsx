// 管理员飞书机器人页：复用机器人管理组件，跨租户列出与维护全部机器人。
import FeishuBotManager from "../../components/FeishuBotManager";

export default function FeishuBotsPage() {
  return (
    <FeishuBotManager
      basePath="/api/v1/admin/feishu-bots"
      listPath="/api/v1/admin/feishu-bots"
      title="全平台飞书机器人"
      callbackHint
    />
  );
}
