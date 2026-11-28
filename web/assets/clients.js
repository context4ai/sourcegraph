// Connection examples use the current deployment. Browser cookies are never exported.
(function () {
  'use strict';
  // The current site's address; with prod set, the site's production entry
  // (config/deployment.json "production_entry").
  var D=window.DEPLOYMENT, REPO=D.example_repo, prod=false, endpoint, url;
  // Names and install commands of this deployment (config/deployment.json).
  var MCP=D.mcp_server_name||'sourcegraph', SKILL=(D.skill||{}).install||'', CLI=D.cli||{};
  var CLI_INSTALL=CLI.install||('npm i -g '+(CLI.package||'@c4a/sourcegraph')+(CLI.registry?' --registry '+CLI.registry:''));
  function address(){var e=prod&&window.App&&App.productionEntry&&App.productionEntry();endpoint=e?e.url:location.origin+'/sourcegraph';url=endpoint+'/mcp?plugins=auto';}
  address();
  // null follows the access policy: a token is required when anonymous reads are off.
  var tokenChoice=null;
  function withToken(){return tokenChoice!==null?tokenChoice:(!window.API || !API.policy.public_read);}
  function configurations() {
    address();
    var secured=withToken(), token='Authorization: Bearer <service-token>';
    var header=function(pad){return secured?',\n'+pad+'"headers": { "Authorization": "Bearer <service-token>" }':'';};
    return [
      {id:'skills',label:'Skills',code:'# 安装 Skill（自动装到 Claude Code、Codex、Cursor 等）\n'+SKILL+'',note:['Skill 介绍 Sourcegraph 的基础知识，以及如何用 MCP 或 CLI 查询和维护仓库；与 MCP 或 CLI 标签中的配置配合使用','The skill explains Sourcegraph and how to query and maintain repositories with MCP or the CLI; use it together with the MCP or CLI tab']},
      {id:'mcp',label:'mcp.json',code:'{\n  "mcpServers": {\n    "'+MCP+'": {\n      "type": "http",\n      "url": "'+url+'"'+header('      ')+'\n    }\n  }\n}',note:['StreamableHTTP 类型 MCP 的配置方法，放进客户端的 MCP 配置文件或平台配置即可启用','StreamableHTTP MCP configuration. Put it in your client\'s MCP config file or platform settings to enable it']},
      {id:'claude',label:'Claude Code',code:'claude mcp add --transport http '+MCP+' \"'+url+'\"'+(secured?" \\\n  --header '"+token+"'":'')},
      {id:'codex',label:'Codex',code:'# ~/.codex/config.toml\n[mcp_servers.'+MCP+']\nurl = "'+url+'"'+(secured?'\nbearer_token_env_var = "SOURCEGRAPH_API_TOKEN"':'')},
      {id:'cursor',label:'Cursor',code:'// ~/.cursor/mcp.json\n{\n  "mcpServers": {\n    "'+MCP+'": {\n      "url": "'+url+'"'+header('      ')+'\n    }\n  }\n}'},
      {id:'bash',label:'CLI',code:'# 安装（Node 18+）\n'+CLI_INSTALL+'\n'+(secured?'\n# 浏览器确认后保存 90 天令牌\nsourcegraph login --url '+endpoint+'\n':'')+'\n# 参数与 rg 相同：-F -i -l -g，PATTERN 之后可以跟目录\nsourcegraph search --url '+endpoint+' -r '+REPO+' \\\n  -g \'*.ts\' \'OnboardingVersion\' src\n\n# 用搜索结果里的 commit 继续读\nsourcegraph read --url '+endpoint+' '+REPO+' \\\n  src/services/onboarding.ts --rev <commit> --start 1 --end 40',note:['sourcegraph --help 查看全部命令：登记与管理仓库、任务、个人与站点设置','sourcegraph --help lists every command: registering and managing repositories, jobs, personal and site settings']},
      {id:'http',label:'HTTP',code:"curl -s -X POST '"+endpoint+"/api/search?repo="+encodeURIComponent(REPO)+"'"+(secured?" \\\n  -H '"+token+"'":'')+" \\\n  -H 'Content-Type: application/json' \\\n  -d '{\"Pattern\":\"timeout\",\"IgnoreCase\":true,\"Paths\":[\"src\"]}'"}
    ].filter(function(c){return c.id!=='skills'||SKILL;});
  }
  window.Clients={get URL(){address();return url;},get prod(){return prod;},set prod(v){prod=!!v;},get withToken(){return withToken();},set withToken(v){tokenChoice=v===null?null:!!v;},get list(){return configurations();},byId:function(id){var list=configurations();return list.find(function(c){return c.id===id;})||list.find(function(c){return c.id==='mcp';})||list[0];}};
})();
