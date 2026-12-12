// 租户飞书机器人页：普通用户自助登记与维护归属自己的机器人。
import FeishuBotManager from "../components/FeishuBotManager";

export default function FeishuBotsPage() {
  return (
    <FeishuBotManager
      basePath="/api/v1/feishu/bots"
      listPath="/api/v1/feishu/my-bots"
      title="我的飞书机器人"
      createLabel="新增机器人"
      emptyDescription="新增飞书机器人后，可绑定到已发布的助手。"
    />
  );
}
