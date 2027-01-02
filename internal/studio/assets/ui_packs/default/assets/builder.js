/** Build with AI: the conversation, its context and the review of proposals. */
import {$, el, on, status, button, field, modal, preference, sendDraft, renderDiff} from "./ui.js";
import {runBuilder, activityCard} from "./agui.js";
import {reviewMCP} from "./mcp.js";

/** Share the open project through app, and return the actions other screens use. */
export function createBuilder(app) {
const {state,api,studio}=app;
const conversations=new Map();
const conversationTemplate=$("conversation").cloneNode(true);

/** Store builder drafts and proposals with their project, never with the visible tab. */
function builderConversation(project) {
  if(!conversations.has(project))conversations.set(project,{host:conversationTemplate.cloneNode(true),draft:"",history:[]});
  return conversations.get(project);
}

/** Restore project-specific authoring history without losing asynchronous proposal cards. */
function selectConversation(previous,identity) {
  if(previous)builderConversation(previous).draft=$("prompt").value;
  const conversation=builderConversation(identity);
  $("conversation").replaceWith(conversation.host);$("prompt").value=conversation.draft;
}

/** Append inert conversation text and reveal the latest provider result. */
function message(text,kind="assistant",project=state.project?.id) {
  const node=el("div",text,"message "+kind);builderConversation(project).host.append(node);node.scrollIntoView({block:"nearest"});return node;
}

/** Generate a real model proposal, with source sharing and apply kept separate. */
async function sendPrompt(event) {
  event.preventDefault();
  if(!state.project||state.prompting) return;
  if(state.dirty) throw new Error("Save your source edits before sending them to the model.");
  const project=state.project.id,prompt=$("prompt").value.trim(),model=$("model").value.trim();
  if(!prompt) return;
  state.prompting=true;$("send-prompt").disabled=true;app.showSide("assistant");
  const conversation=builderConversation(project),history=conversation.history.slice(-6);
  conversation.history.push({role:"user",text:prompt.slice(0,8000)});
  preference("model",model);message(prompt,"user");
  const pending=message("The builder is reading source and preparing a code proposal…");pending.classList.add("pending");
  const controller=new AbortController(),activity=activityCard(pending,()=>controller.abort());
  try {
    const proposal=await sendDraft($("prompt"),submitted=>runBuilder({project,prompt:submitted,model,history,...assistantLimits(),paths:[...state.context],allow_related_source:$("allow-related-source").checked,allow_fused_discovery:$("allow-fused-discovery").checked},{signal:controller.signal,activity:text=>activity.update(text),transport:studio.transport}),()=>state.project?.id===project);
    conversation.history.push({role:"assistant",text:proposal.summary.slice(0,8000)});
    conversation.history=conversation.history.slice(-6);
    activity.finish(proposal.kind==="message"?"Builder replied":"Proposal ready for review");
    if(proposal.kind==="message")message(proposal.summary,"assistant",project);else proposalCard(project,proposal);
  } catch(problem) {activity.finish(problem.name==="AbortError"?"Stopped — no changes applied":problem.message);if(problem.name!=="AbortError")pending.classList.add("error");}
  finally {state.prompting=false;$("send-prompt").disabled=!state.project;}
}

/** Retain proposals with their original project identity across navigation. */
function proposalCard(project,proposal) {
  const card=el("section","","proposal-card");
  card.append(el("h3",`✧ ${proposal.files.length} proposed file ${proposal.files.length===1?"change":"changes"}`),el("p",proposal.summary),el("p",`Project: ${project}`));
  if(proposal.context_paths) card.append(el("p",`Source read: ${proposal.context_paths.join(", ")}`));
  for(const file of proposal.files) card.append(el("div",(file.revision?"~ ":"+ ")+file.path,"proposal-path"));
  const review=button("Review changes ↗",()=>{if(proposal.mcp_review){requireSavedForMCP();return reviewMCP(api,proposal,async()=>{recordApplied(project,proposal,review);await refreshAppliedProject(project);});}return reviewProposal(project,proposal,review);},"button primary");card.append(review);builderConversation(project).host.append(card);card.scrollIntoView({block:"nearest"});
}

/** Keep source buffers from being silently invalidated by an MCP configuration review. */
function requireSavedForMCP(){if(state.dirty)throw new Error("Save your source edits before configuring MCP connections.");}

/** Review every proposed file against its exact original text before one conflict-checked apply. */
function reviewProposal(project,proposal,reviewButton) {
  const form=modal("Review proposed changes",proposal.summary,"Apply to project",async()=>{
    if(state.dirty) throw new Error("Save your editor changes before applying a proposal.");
    if(proposal.pack_review)await api("packs/apply","POST",{review:proposal.pack_review});
    else await api("files","PUT",{project,files:proposal.files.map(({path,text,revision})=>({path,text,revision}))});
    recordApplied(project,proposal,reviewButton);
    await refreshAppliedProject(project);
  },true);
  const tabs=el("div","","review-tabs"),preview=el("div","","review-diff");form.append(tabs,preview);
  const choose=file=>{renderDiff(preview,file);for(const tab of tabs.children)tab.classList.toggle("active",tab.textContent===file.path);};
  for(const file of proposal.files) tabs.append(button(file.path,()=>choose(file),""));
  choose(proposal.files[0]);
}

/** Record confirmed writes in both the visible conversation and the builder's next-turn context. */
function recordApplied(project,proposal,reviewButton) {
  if(reviewButton.disabled)return;
  reviewButton.textContent="Applied to project ✓";reviewButton.disabled=true;
  const count=proposal.files.length,paths=proposal.files.map(file=>file.path);
  const title=`✓ Successfully applied ${count} ${count===1?"file":"files"}`;
  reviewButton.closest(".proposal-card").querySelector("h3").textContent=title;
  const note=message("","applied-note",project);note.setAttribute("role","status");
  note.append(el("strong",title),el("p",proposal.summary));
  const files=el("ul");for(const path of paths)files.append(el("li",path));note.append(files);
  note.append(el("p",proposal.mcp_review?"Restart your agent to use the connection.":"Saved to your project. Run your agent to try the changes.","small muted"));
  const conversation=builderConversation(project);
  conversation.history.push({role:"assistant",text:`Applied successfully to ${project}: ${paths.join(", ")}. ${proposal.summary}`.slice(0,8000)});
  conversation.history=conversation.history.slice(-6);
  note.scrollIntoView({block:"nearest"});
}

/** A refresh failure must not turn a committed edit into an invitation to apply it again. */
async function refreshAppliedProject(project) {
  status("Changes applied. Run your agent to try them in a conversation.");
  if(state.project?.id!==project)return;
  try {await app.refreshProject();if(state.document)await app.openFile(state.document.path,true);}
  catch(problem) {status(`Changes were saved, but the view could not refresh: ${problem.message}`);}
}

/** Apply local model-budget preferences over the validated host defaults. */
function assistantLimits() {
  return {timeout:Number(preference("ai-timeout") || state.workspace.llm.timeout),max_tokens:Number(preference("ai-max-tokens") || state.workspace.llm.max_tokens)};
}

/** Configure bounded provider budgets for subsequent proposals. */
function providerHelp() {
  let timeout,tokens;
  const form=modal("Connect your model","Build with AI sends your request, the selected source and the Harnest guides to a model you choose. A company pack can set the model, endpoint, limits and CA certificates. Your own environment variables override it. Set credentials in the terminal that starts Studio, then start Studio again.","Save",async()=>{preference("ai-timeout",timeout.value);preference("ai-max-tokens",tokens.value);});
  const limits=assistantLimits();
  timeout=field(form,"Model timeout (seconds)",limits.timeout,{type:"number",min:1,max:1800,step:1,required:true,hint:"Per provider call. Range: 1–1800 seconds."});
  tokens=field(form,"Maximum output tokens",limits.max_tokens,{type:"number",min:1,max:131072,step:1,required:true,hint:"Your provider may impose a lower limit."});
  form.append(el("pre","# openai/, anthropic/, gemini/ or ollama/ and the model name:\nexport HARNEST_BUILDER_MODEL=openai/your-model\n\n# Use your provider's standard key environment variable,\n# or a builder-specific key:\nexport HARNEST_BUILDER_API_KEY=...\n\n# Optional compatible endpoint:\nexport HARNEST_BUILDER_API_BASE=https://your-endpoint/v1\n\n# Optional company CA certificates:\nexport HARNEST_BUILDER_CA_BUNDLE=/path/to/company-ca.pem","command-preview"));
  form.append(el("p","Provider requests include your prompt and selected source files. Credentials are read only by the local server.","empty-note"));
}

/** List precisely which source files will be shared with the configured model provider. */
function renderContext() {
  const host=$("context-files");host.replaceChildren();
  for(const path of state.project?.files||[]) {
    const label=el("label"), checkbox=el("input");checkbox.type="checkbox";checkbox.checked=state.context.has(path);
    checkbox.addEventListener("change",()=>{if(checkbox.checked)state.context.add(path);else state.context.delete(path);updateContextCount();});
    label.append(checkbox,document.createTextNode(path));host.append(label);
  }
  updateContextCount();
}

/** Keep context selection visible even when the disclosure is collapsed. */
function updateContextCount() {$("context-count").textContent=`${state.context.size} files`;}

/** Suggested prompts populate editable input; they never silently send workspace source. */
function bindAssistant() {
  on($("prompt-form"),"submit",sendPrompt);on($("provider-help"),"click",providerHelp);
  document.addEventListener("click",event=>{const node=event.target.closest("[data-prompt]");if(node){if(!state.project){app.createProject({prompt:node.dataset.prompt});return;}$("prompt").value=node.dataset.prompt;$("prompt").focus();}},{signal:app.lifecycle.signal});
}

return {builderConversation,selectConversation,message,sendPrompt,proposalCard,requireSavedForMCP,reviewProposal,recordApplied,refreshAppliedProject,assistantLimits,providerHelp,renderContext,updateContextCount,bindAssistant};
}
