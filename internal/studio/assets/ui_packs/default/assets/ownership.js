/** Move capabilities between agents. */
import {el, status, select, modal, preference} from "./ui.js";
import {projectRoot} from "./canvas.js";

/** Remap both exact files and descendants of complete package moves. */
export function movedPath(path,moves) {
  if(!path)return path;
  for(const move of moves) {
    if(path===move.from)return move.to;
    if(path.startsWith(move.from+"/"))return move.to+path.slice(move.from.length);
  }
  return path;
}

/** Share the open project through app, and return the actions other screens use. */
export function createOwnership(app) {
const {state,api}=app;

/** Validate the destination of any dragged edge without changing its source optimistically. */
async function reconnectEdge(edge,endpoint,target) {
  if(app.canvas.mode==="workflow") {
    if(!target) {app.editConnection(edge);return;}
    const next={...edge,[endpoint]:target.id};delete next.index;
    const edges=state.project.graph.edges.map((item,index)=>index===edge.index?next:item);
    await app.saveEdges(state.project,edges);return;
  }
  const rootId=projectRoot(state.project);
  const subject=app.canvas.nodes.find(node=>node.id===(edge.target===rootId?edge.source:edge.target));
  await editOwnership(subject,target?.ownerId||target?.id);
}

/** Keep source selection, context and expansion consistent after a file or package move. */
async function finishOwnership(project,result,paths,owner) {
  const layoutKey=`layout:${project.id}:architecture:categories`, positions=preference(layoutKey)||{};
  for(const move of result.moves) {delete positions[move.from];delete positions[move.to];}
  preference(layoutKey,positions);
  state.context=new Set([...state.context].map(path=>movedPath(path,result.moves)));
  const documentPath=movedPath(state.document?.path,result.moves);
  const expanded=new Set(preference(`expanded:${project.id}`)||[]);
  const agentPath=movedPath(owner,result.moves);
  const rootId=projectRoot(project);
  for(const agent of project.ownership.agents) {
    const path=movedPath(agent.id,result.moves);
    expanded.add(path);expanded.add(`category:subagent${path===rootId?"":":"+path}`);
  }
  for(const kind of ["tool","mcp","skill","subagent"])expanded.add(`category:${kind}${agentPath===rootId?"":":"+agentPath}`);
  for(const path of paths)expanded.add("folder:"+movedPath(path,result.moves));
  preference(`expanded:${project.id}`,[...expanded]);
  await app.refreshProject();
  const path=movedPath(paths[0],result.moves);
  const selected=app.canvas.nodes.find(node=>node.path.replace(/\/$/,"")===path);
  if(selected)app.canvas.choose(selected);
  if(documentPath && documentPath!==state.document?.path)await app.openFile(documentPath,true);
  status("Connection saved. Source ownership now matches the canvas.");
}

/** Preview all moves through server validation, including category batches and skill assets. */
async function editOwnership(subject,suggestedOwner) {
  const project=state.project, ownership=project?.ownership;
  if(!ownership?.available)throw new Error(ownership?.reason||"Refresh the project before reconnecting.");
  const node=typeof subject==="string"?app.canvas.nodes.find(item=>item.id===subject||item.path===subject):subject;
  const selected=node?.resources || ownership.resources.filter(item=>item.path===subject);
  const paths=selected.length?selected.map(item=>item.path):[node?.path||String(subject)];
  const content=el("div","","dialog-form");
  const owner=select(content,"Assign to agent",ownership.agents.map(agent=>[agent.id,agent.name]),suggestedOwner||selected[0]?.owner||projectRoot(project));
  const preview=el("pre","","command-preview");content.append(preview);
  const body=destination=>({project:project.id,resources:paths,owner:destination,revision:ownership.revision});
  const render=result=>{preview.textContent=result.moves.map(move=>`${move.from}\n→ ${move.to}`).join("\n\n")+result.created.map(path=>`\nCreate ${path}`).join("");};
  // A dropped invalid target is rejected before any dialog or file mutation.
  if(suggestedOwner)render(await api("ownership/preview","POST",body(suggestedOwner)));
  else preview.textContent="Choose a receiving agent to validate this connection.";
  let request=0;
  owner.addEventListener("change",async()=>{
    const current=++request;
    try {const result=await api("ownership/preview","POST",body(owner.value));if(current===request)render(result);}
    catch(problem){if(current===request)preview.textContent=problem.message;}
  });
  const form=modal("Reconnect capability", "Move the selected capability or category into an agent’s native scope. Skill packages and subagent branches move with their supporting files.", "Save connection", async()=>{
    if(state.dirty)throw new Error("Save or reload your unsaved source changes before reconnecting.");
    const result=await api("ownership","PUT",body(owner.value));
    await finishOwnership(project,result,paths,owner.value);
  });
  form.append(content);
}

return {reconnectEdge,finishOwnership,editOwnership};
}
