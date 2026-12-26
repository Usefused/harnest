import {StudioEditor} from "./editor.js";
import {AgentExperience} from "./experience.js";
import {mcpPanel} from "./mcp.js";
import {$, el, on, error, status, button, preference, buildFileTree, renderFileTree} from "./ui.js";
import {Canvas, ICONS, projectRoot} from "./canvas.js";
import {attachDrawer} from "./drawer.js";
import {createProjects} from "./projects.js";
import {createCapabilities} from "./capabilities.js";
import {createExtensions} from "./extensions.js";
import {createOwnership} from "./ownership.js";
import {createWorkflow} from "./workflow.js";
import {createTerminal} from "./terminal.js";
import {createBuilder} from "./builder.js";
import {createPacks} from "./packs.js";

/** Mount the default workspace through the public Studio host contract. */
export async function activate(studio, host) {
await studio.mountHTML(host, "index.html");
const lifecycle=new AbortController();
const rightPanel=attachDrawer({panel:$("studio-assistant-panel"),toggle:$("assistant-toggle"),dialog:$("assistant-drawer"),body:$("assistant-drawer-body"),close:$("assistant-drawer-close")});
const state = {workspace:null, project:null, document:null, dirty:false, library:"components", view:"canvas", context:new Set(), jobs:[], jobId:null, observed:new Set(), callbacks:new Map(), projectRequest:0, fileRequest:0, inspectorRequest:0, prompting:false};
const canvas = new Canvas($("canvas-host"), {drop:(kind,point)=>addComponent(kind,point).catch(error), open:path=>openFile(path).catch(error), select:node=>inspect(node).catch(error), connect:(source,target)=>editConnection({source,target}), edge:edge=>editConnection(edge), assign:(resource,owner)=>editOwnership(resource,owner).catch(error), reconnect:(edge,endpoint,target)=>reconnectEdge(edge,endpoint,target).catch(error), hint:status, zoom:value=>{$("zoom-label").textContent=value+"%";}});
let connecting = false;
let connected = false;
const sourceEditor=new StudioEditor({host:$("source-editor"),textarea:$("code-editor"),status:$("lint-status"),request:body=>api("diagnostics","POST",body),changed:editorChanged});
const modViews=new Map();
const collapsedFolders=new Map();
const experience=new AgentExperience({api,project:()=>state.project,dirty:()=>state.dirty,view:setView,
  track:job=>{state.jobs=state.jobs.filter(item=>item.id!==job.id);state.jobs.push(job);state.jobId=job.id;renderJobs();},
  logs:job=>{if(job){state.jobId=job.id;$("terminal").hidden=false;renderJobs();}},
  build:async(project,prompt)=>{await openProject(project);if(state.project?.id!==project)return;setView("canvas");showSide("assistant");$("prompt").value=prompt;$("prompt").focus();}});

// Each screen has its own module. They reach each other and the open project only through app.
const app={state,api,studio,lifecycle,canvas,experience,connected:()=>connected,canLeave,refreshWorkspace,openProject,refreshProject,renderCanvas,openFile,resetEditor,showSide};
for(const create of [createProjects,createCapabilities,createExtensions,createOwnership,createWorkflow,createTerminal,createBuilder,createPacks])Object.assign(app,create(app));
const {createProject,openFolder,addComponent,newFile,deleteCapability,deletedCapabilities,extensionPanel,reconnectEdge,editOwnership,convertWorkflow,addStep,removeStep,editConnection}=app;
const {command,checksMenu,pollJobs,stopPolling,renderJobs,bindJobs,selectConversation,proposalCard,requireSavedForMCP,renderContext,bindAssistant,showPacks,renderPackLibrary}=app;

/** Keep workspace actions unavailable until the authenticated workspace has loaded. */
function connectionState(ready, message="") {
  connected=ready;studio.state.publish("connection",{ready,message});
  for(const id of ["new-project","open-project","project-select","mobile-project-select","refresh","studio-packs"]) $(id).disabled=!ready;
  $("connection-panel").hidden=ready;
  $("connection-message").textContent=message || "Connecting to your local workspace…";
  $("connection-form").hidden=ready || !message;
  $("connection-label").textContent=ready?"Local workspace":message?"Disconnected":"Connecting";
  $("welcome").hidden=!ready || Boolean(state.project);
}

/** Retry startup in place; never bind duplicate handlers or start duplicate polling loops. */
async function connect() {
  if(connecting) return;
  connecting=true;stopPolling();connectionState(false);
  try { await start(); }
  catch(problem) {connectionState(false,problem.message);status(problem.message);}
  finally {connecting=false;}
}

/** Let the host consume replacement launch credentials without exposing them to packs. */
async function reconnect(event) {
  event.preventDefault();
  studio.authorize($("launch-url").value.trim());
  $("launch-url").value="";
  await connect();
}

/** Delegate authenticated transport to the host shared by all trusted UI packs. */
async function api(path, method="GET", body) {
  try {
    const value=await studio.request(path, method, body);
    lifecycle.signal.throwIfAborted();return value;
  } catch(problem) {
    if(!lifecycle.signal.aborted&&problem.status===401)connectionState(false,problem.message);
    throw problem;
  }
}

/** Load independent app state, then restore a project only if it still exists on disk. */
async function start() {
  await refreshWorkspace();
  const saved=preference("project"), projects=state.workspace.projects;
  let selected=projects.find(p=>p.id===saved);
  if(!selected && /^([/\\]|[A-Za-z]:)/.test(saved||"") && preference("last-folder")) {
    try {const opened=await api("project/open","POST",{path:preference("last-folder")});await refreshWorkspace();selected=state.workspace.projects.find(p=>p.id===opened.project);}
    catch(problem){error(problem);}
  }
  selected ||= projects[0];
  if(selected) await openProject(selected.id);
  else { renderLibrary(); status("Create an agent to start building."); }
  connectionState(true);
  pollJobs();
}

/** Refresh project discovery without resetting unsaved editor content or selected context. */
async function refreshWorkspace() {
  state.workspace=await api("workspace");
  // Only the original agent inside a company CLI can have extensions.
  $("extensions").hidden=Boolean(state.workspace.cli.agent_pack);
  const picker=$("project-select"), selected=state.project?.id || picker.value;
  picker.replaceChildren();
  if(!state.workspace.projects.length) { const option=el("option","No projects yet"); option.value=""; picker.append(option); }
  for(const project of state.workspace.projects) { const option=el("option",project.label || project.name); option.value=project.id; option.title=project.path; picker.append(option); }
  picker.value=selected;
  $("mobile-project-select").replaceChildren(...[...picker.options].map(option=>option.cloneNode(true)));
  $("mobile-project-select").value=selected;
  if(!$("model").value) $("model").value=preference("model") || state.workspace.llm.model;
}

/** Prevent project or file navigation from silently discarding an in-progress edit. */
function canLeave() { return !state.dirty || window.confirm("This file has unsaved edits. Discard those edits and continue?"); }

/** Apply only the latest requested project snapshot when users switch quickly. */
async function openProject(identity, force=false) {
  if(!identity) return;
  if(!force && !canLeave()) { for(const id of ["project-select","mobile-project-select"]) $(id).value=state.project?.id||""; return; }
  const ticket=++state.projectRequest;
  const project=await api("project?project="+encodeURIComponent(identity));
  if(ticket!==state.projectRequest) return;
  const changed=state.project?.id!==identity;
  const previous=state.project?.id;
  if(changed)selectConversation(previous,identity);
  state.project=project; studio.state.publish("project",{id:project.id,name:project.config.name,framework:project.config.framework}); preference("project",identity); preference("last-folder",project.path); $("project-select").value=identity;$("mobile-project-select").value=identity;
  if(changed) { state.fileRequest++; state.inspectorRequest++; state.document=null; const rootId=projectRoot(project); state.context=new Set([rootId,"instructions.md","config.yaml","go.mod"].filter(p=>project.files.includes(p))); resetEditor(); setView("canvas"); }
  $("project-title").textContent=project.config.name;
  $("framework-tag").textContent=project.config.framework.toUpperCase(); $("framework-tag").hidden=false;
  $("project-description").textContent=`${project.config.framework} · ${project.config.mode} · ${project.files.length} files`;
  for(const id of ["compile","run-menu","new-file","send-prompt","extensions","mcp-connections","deleted-capabilities","step-build","step-connect","step-run","run-agent","try-tab"]) $(id).disabled=false;
  $("send-prompt").disabled=state.prompting;
  $("welcome").hidden=true; $("canvas-controls").hidden=false; $("canvas-legend").hidden=false;
  if(!project.graph.available) $("canvas-mode").value="architecture";
  renderLibrary(); renderContext(); renderCanvas();
  if(!changed)return;
  experience.select();
  status(`Opened ${project.config.name}. Source changes save directly to your workspace.`);
}

/** Refresh canvas and source inventory while retaining unsaved editor buffers. */
async function refreshProject() {
  await refreshWorkspace();
  if(state.project) await openProject(state.project.id,true);
}

/** Make the active canvas's topology controls match what the source parser can edit. */
function renderCanvas() {
  const mode=$("canvas-mode").value;
  canvas.render(state.project,mode);
  $("canvas-legend").querySelector("span").textContent=mode==="workflow"?"Source-backed workflow":"Drag either end of a connection to reconnect";
  workflowControls();
  if(mode==="workflow") status("Drag between node ports to connect. Select an edge to edit or remove it.");
}

/** Offer workflow controls only for a project whose graph the server can edit. */
function workflowControls() {
  const graph=state.view==="canvas"&&state.project?.graph;
  $("canvas-mode").hidden=!graph?.available;
  $("create-workflow").hidden=!graph||graph.available;
  $("create-workflow").disabled=!graph?.convertible;
  $("create-workflow").title=graph?.reason&&!graph.convertible?`Not available here: ${graph.reason}.`:"Make this agent the first step of a workflow";
  for(const id of ["add-step","connect-nodes"])$(id).hidden=!graph?.available||$("canvas-mode").value!=="workflow";
}

/** Group the full capability catalogue and keep palette drops identical to click actions. */
function renderLibrary() {
  const host=$("library"), search=$("library-search").value.toLowerCase().trim(); host.replaceChildren();
  $("file-count").textContent=state.project?.files.length||0;
  if(state.library==="files") { renderFiles(host,search); return; }
  renderPackLibrary(host,search);
  const groups=new Map();
  for(const item of state.workspace?.catalog||[]) {
    if(!`${item.title} ${item.description}`.toLowerCase().includes(search)) continue;
    if(!groups.has(item.group)) { const group=el("section","","library-group");group.append(el("h3",item.group));host.append(group);groups.set(item.group,group); }
    const card=button("",()=>addComponent(item.kind),"palette-card");
    card.title=item.description; card.setAttribute("aria-label",`Add ${item.title}`); card.draggable=Boolean(state.project);
    card.append(el("span",ICONS[item.kind]||"◇","palette-icon"),el("strong",item.title),el("span","⠿","grip"));
    card.addEventListener("dragstart",event=>{event.dataTransfer.setData("application/harnest-component",item.kind);event.dataTransfer.effectAllowed="copy";});
    groups.get(item.group).append(card);
  }
  if(!host.children.length) host.append(el("p","No matching components.","empty-note"));
}

/** Keep folder expansion separate for each project across searches and source refreshes. */
function projectFolders() {
  const identity=state.project?.id;
  if(!collapsedFolders.has(identity))collapsedFolders.set(identity,new Set());
  return collapsedFolders.get(identity);
}

/** Show the source hierarchy while retaining full paths for opening and filtering files. */
function renderFiles(host,search) {
  const nodes=buildFileTree(state.project?.files||[],search);
  renderFileTree(host,nodes,{collapsed:projectFolders(),selected:state.document?.path,search,open:openFile});
  if(!nodes.length)host.append(el("p",state.project?"No matching source files.":"Create or open a project to see its files.","empty-note"));
}

/** Switch between native file navigation and draggable capability creation. */
function setLibrary(name) {
  state.library=name;
  document.querySelector(".library-foot").hidden=name==="files";
  for(const key of ["components","files"]) { $(key+"-tab").classList.toggle("active",name===key);$(key+"-tab").setAttribute("aria-selected",String(name===key)); }
  $("library-search").value="";$("library-search").placeholder=name==="files"?"Find a file…":"Find a component…";renderLibrary();
}

/** Keep editor buffers alive while viewing the canvas. */
function setView(name) {
  state.view=name;
  for(const [id,view] of modViews){view.host.hidden=name!==id;view.tab.classList.toggle("active",name===id);view.tab.setAttribute("aria-selected",String(name===id));}
  document.querySelector('[data-studio-slot="workspace.tabs"]').hidden=!modViews.has(name);
  for(const key of ["canvas","code","try"]) { $(key+"-tab").classList.toggle("active",name===key);$(key+"-tab").setAttribute("aria-selected",String(name===key));$(key+"-pane").hidden=name!==key; }
  workflowControls();
  if(name==="code") setLibrary("files");
  if(name==="canvas")canvas.viewport();
  if(name==="try")experience.poll().catch(error);
}

/** Bind the editor to a captured project and ignore late replies after navigation. */
async function openFile(path,force=false) {
  if(!state.project || (!force && !canLeave())) return;
  const project=state.project.id,ticket=++state.fileRequest;
  const document=await api(`file?project=${encodeURIComponent(project)}&path=${encodeURIComponent(path)}`);
  if(ticket!==state.fileRequest || state.project.id!==project) return;
  state.document={...document,project};state.dirty=false;
  $("code-editor").value=document.text;$("code-editor").disabled=false;$("file-path").textContent=path;
  $("file-format").textContent=path.split(".").at(-1).toUpperCase()+" · UTF-8";
  // Opening a file from the canvas also reveals its location in the Files tree.
  const parents=path.split("/");parents.pop();
  while(parents.length){projectFolders().delete(parents.join("/"));parents.pop();}
  if(state.library==="files")renderLibrary();
  $("reload-file").disabled=false;editorChanged();setView("code");sourceEditor.focus();
}

/** Clear ownership whenever the selected project changes. */
function resetEditor() {
  state.dirty=false;$("code-editor").value="";$("code-editor").disabled=true;$("file-path").textContent="Select a file";$("reload-file").disabled=true;editorChanged();
}

/** Track unsaved source while synchronizing the visible editor and draft diagnostics. */
function editorChanged() {
  state.dirty=Boolean(state.document && $("code-editor").value!==state.document.text);
  $("dirty-label").hidden=!state.dirty;$("save-file").disabled=!state.dirty;
  sourceEditor.sync($("code-editor").value,state.document?.path,state.document?.project,$("code-editor").disabled);
}

/** Save the reviewed revision; preserve edits typed while the request was in flight. */
async function saveFile() {
  if(!state.document || !state.dirty) return;
  const original=state.document, text=$("code-editor").value;
  $("save-file").disabled=true;
  try {
    const result=await api("files","PUT",{project:original.project,files:[{path:original.path,revision:original.revision,text}]});
    if(state.document===original) state.document={...result.files[0],project:original.project};
    editorChanged();await refreshProject();status(`Saved ${original.path}. Build the agent to validate its behavior.`);
  } finally {editorChanged();}
}

/** Inspect a component without replacing the active unsaved source buffer. */
async function inspect(node) {
  const host=$("inspector-content"), ticket=++state.inspectorRequest;
  showSide("inspector");host.replaceChildren();
  const item=state.workspace.catalog.find(c=>c.kind===node.kind);
  host.append(el("span",(item?.title||node.kind).toUpperCase(),"eyebrow"),el("h2",node.title,"inspector-title"),el("div",node.path,"inspector-path"),el("p",item?.description||"An explicit node in the agent workflow."));
  const resource=node.resource || state.project.ownership?.resources.find(item=>item.path===node.path);
  if(node.step){inspectStep(host,node);return;}
  if(resource || node.resources?.length) host.append(button("Change agent…",()=>editOwnership(node),"button secondary"));
  if(!node.id.startsWith("category:") && node.path.includes("/")) host.append(button("Delete capability…",()=>deleteCapability(node),"button secondary"));
  if(node.ownerId && node.group) host.append(button("Edit agent source ↗",()=>openFile(node.path),"button primary"));
  if(node.group) {
    host.append(el("p",`${node.files.length} source file${node.files.length===1?"":"s"}. Expand categories on the canvas or open a file below.`));
    for(const path of node.files) host.append(button(path,()=>openFile(path),"file-item"));
    return;
  }
  host.append(button("Edit source ↗",()=>openFile(node.path),"button primary"));
  if(node.expression) host.append(el("pre",node.expression));
  else {
    const document=await api(`file?project=${encodeURIComponent(state.project.id)}&path=${encodeURIComponent(node.path)}`);
    if(ticket!==state.inspectorRequest) return;
    host.append(el("pre",document.text.slice(0,6000)+(document.text.length>6000?"\n… Open the editor for the full file.":"")));
  }
}

/** Show the agent behind a step of the workflow and offer only changes to the workflow itself. */
function inspectStep(host,node) {
  if(node.step.kind!=="join")host.append(button("Edit source ↗",()=>openFile(node.path),"button primary"));
  if(node.step.expression)host.append(el("pre",node.step.expression.slice(0,6000)));
  if(node.step.inline)host.append(el("p","This step contains the definition of its agent. Remove it in the source file.","small muted"));
  else host.append(button("Remove step…",()=>removeStep(node.id),"button secondary"));
}

/** Keep prompt history available while inspecting graph components. */
function showSide(name) {
  for(const key of ["assistant","inspector"]) {$(key+"-tab").classList.toggle("active",name===key);$(key+"-tab").setAttribute("aria-selected",String(name===key));$(key+"-content").hidden=name!==key;}
  rightPanel.open();
}

/** Bind single-instance controls once; source and job refreshes replace only their own content. */
function bind() {
  bindNavigation();bindEditor();bindJobs();bindAssistant();
  on($("new-project"),"click",()=>studio.commands.execute("studio.project.create"));
  on($("appearance"),"click",()=>studio.commands.execute("studio.appearance"));
  on($("step-build"),"click",()=>{setView("canvas");showSide("assistant");$("prompt").focus();});
  on($("step-connect"),"click",()=>{requireSavedForMCP();return mcpPanel(api,state.project,refreshProject);});
  on($("step-run"),"click",()=>setView("try"));
  on($("studio-packs"),"click",showPacks);
  on($("open-project"),"click",openFolder);on($("extensions"),"click",extensionPanel);
  on($("mcp-connections"),"click",()=>{requireSavedForMCP();return mcpPanel(api,state.project,refreshProject);});
  on($("compile"),"click",()=>command({action:"compile"}));on($("run-menu"),"click",checksMenu);
  on($("deleted-capabilities"),"click",deletedCapabilities);
  on($("new-file"),"click",newFile);on($("refresh"),"click",async()=>{await refreshProject();status("Reloaded the workspace from disk.");});
  on($("project-select"),"change",()=>openProject($("project-select").value));
  on($("mobile-project-select"),"change",()=>openProject($("mobile-project-select").value));
  $("library-search").addEventListener("input",renderLibrary);
  $("arrange-canvas").addEventListener("click",()=>canvas.arrange());$("zoom-in").addEventListener("click",()=>canvas.scale(1.2));$("zoom-out").addEventListener("click",()=>canvas.scale(1/1.2));$("fit-canvas").addEventListener("click",()=>canvas.fit());
  $("canvas-mode").addEventListener("change",renderCanvas);on($("add-step"),"click",addStep);on($("connect-nodes"),"click",()=>editConnection());on($("create-workflow"),"click",convertWorkflow);
}

/** Tabs expose their selection to both the visual styling and assistive technology. */
function bindNavigation() {
  on($("workspace-focus"),"click",toggleWorkspaceFocus);
  on($("journey"),"click",event=>{if(event.target.closest("button:not(:disabled)"))$("workspace-guide").open=false;});
  on($("workspace-guide"),"keydown",event=>{if(event.key==="Escape"){$("workspace-guide").open=false;$("workspace-guide").querySelector("summary").focus();}});
  for(const key of ["components","files"]) $(key+"-tab").addEventListener("click",()=>setLibrary(key));
  for(const key of ["canvas","code","try"]) $(key+"-tab").addEventListener("click",()=>setView(key));
  for(const key of ["assistant","inspector"]) $(key+"-tab").addEventListener("click",()=>showSide(key));
}

/** Reclaim vertical space without remounting the editor or hiding view and panel navigation. */
function toggleWorkspaceFocus() {
  const focused=document.querySelector('.workspace').classList.toggle('is-focused');
  $("workspace-focus").setAttribute("aria-pressed",String(focused));
  $("workspace-focus").textContent=focused?"Exit focus":"Focus";
  $("workspace-focus").title=focused?"Show workspace headers and tools":"Hide workspace headers and tools";
  $("workspace-guide").open=false;
}

/** Keyboard save and indentation operate on real textarea source, preserving browser undo. */
function bindEditor() {
  $("code-editor").addEventListener("input",editorChanged);
  on($("save-file"),"click",saveFile);on($("reload-file"),"click",()=>openFile(state.document.path));
  window.addEventListener("keydown",event=>{if((event.metaKey||event.ctrlKey)&&event.key==="s"){event.preventDefault();saveFile().catch(error);}},{signal:lifecycle.signal});
}

const releases=[
  studio.commands.register("studio.project.create",options=>createProject(options)),
  studio.commands.register("studio.project.refresh",refreshProject),
  studio.commands.register("studio.file.open",path=>openFile(path)),
  studio.commands.register("studio.editor.isDirty",()=>state.dirty),
  studio.commands.register("studio.jobs.run",command),
  studio.commands.register("studio.notice",status),
  studio.commands.register("studio.proposal.review",(project,proposal)=>{showSide("assistant");proposalCard(project,proposal);}),
  studio.navigation.guard(()=>!state.dirty),
  studio.slots.register("workspace.tabs",registerView),
];
bind();
on($("connection-form"),"submit",reconnect);
window.addEventListener("hashchange",()=>{studio.authorize();connect();},{signal:lifecycle.signal});
await connect();

/** Present contributed workspace views as native tabs without exposing default feature state. */
function registerView(host,item) {
  const tab=button(item.title,()=>setView(item.id),"");
  tab.setAttribute("role","tab");tab.setAttribute("aria-selected","false");
  host.id="view-"+item.id.replaceAll("/","-");host.setAttribute("role","tabpanel");
  tab.id=host.id+"-tab";tab.setAttribute("aria-controls",host.id);host.setAttribute("aria-labelledby",tab.id);host.hidden=true;
  document.querySelector('.view-tabs').append(tab);modViews.set(item.id,{host,tab});
  document.querySelector('[data-studio-slot="workspace.tabs"]').hidden=true;
  return ()=>{tab.remove();modViews.delete(item.id);};
}

return ()=>{lifecycle.abort();stopPolling();clearTimeout(sourceEditor.timer);sourceEditor.generation++;sourceEditor.view.destroy();rightPanel.dispose();releases.forEach(release=>release());};
}
