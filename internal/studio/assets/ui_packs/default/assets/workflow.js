/** Create a workflow and edit its steps and connections in the root agent file. */
import {el, status, button, field, select, modal, $} from "./ui.js";
import {projectRoot} from "./canvas.js";

/** Keep a route's type when its text did not change, because Harnest tells true and "true" apart. */
export function routeValue(text, original) {
  if(original!==undefined&&original!==null&&String(original)===text)return original;
  return text.trim()||null;
}

/** Name the steps that have no way from START, or confirm that everything is connected. */
export function workflowStatus(root, unreachable) {
  if(!unreachable.length)return `Workflow saved to ${root}.`;
  return `Saved to ${root}. Connect ${unreachable.join(", ")} before you run the agent, because nothing leads there yet.`;
}

/** Share the open project through app, and return the actions other screens use. */
export function createWorkflow(app) {
const {state,api}=app;

/** Save a change with the revision the user saw, and refuse to overwrite edits in the open editor. */
async function change(project,path,method,body) {
  const root=projectRoot(project);
  if(state.dirty&&state.document?.path===root)throw new Error(`Save or reload your edits in ${root} before you change the workflow.`);
  const result=await api(path,method,{project:project.id,revision:project.graph.revision,...body});
  if(state.project?.id===project.id) {
    await app.refreshProject();
    // The open editor would otherwise keep the text from before the change.
    if(state.document?.path===root)state.document=null,app.resetEditor();
  }
  status(workflowStatus(root,result.unreachable));
}

/** Make the root agent the first step, and say what that changes for a running agent. */
function convertWorkflow() {
  const project=state.project;
  if(!project?.graph.convertible)return;
  const form=modal("Create a workflow","Your agent becomes the first step. You can then add subagents as further steps and connect them.","Create workflow",async()=>{
    await change(project,"graph/convert","POST",{});
    $("canvas-mode").value="workflow";app.renderCanvas();
  });
  form.append(el("p",`Studio changes ${projectRoot(project)}. The agent keeps its model, instructions, tools and skills. Lifecycle features for a single agent, such as skills_improvement, compaction and online evaluations, do not run for a step.`,"empty-note"));
}

/** Offer the subagents that are not steps yet, and a join for parallel branches. */
function addStep() {
  const project=state.project;
  if(!project?.graph.available)return;
  let step,name,after;
  const {candidates,nodes}=project.graph;
  const form=modal("Add a step","Choose what runs next in this workflow.","Add step",()=>{
    const join=step.value==="join:";
    return change(project,"graph/steps","POST",{kind:join?"join":"agent",name:join?name.value:step.value,after:after.value});
  });
  step=select(form,"Step",[...candidates.map(item=>[item,`${item} · subagent`]),["join:","Join · wait for all branches"]]);
  name=field(form,"Name of the join","join",{required:true,pattern:"[a-z][a-z0-9_]{0,62}",maxLength:63});
  after=select(form,"Runs after",[["START","START · entry point"],...nodes.map(node=>[node.id,node.id])],nodes.at(-1)?.id);
  const note=el("p","","empty-note");form.append(note);
  const update=()=>{
    const join=step.value==="join:";
    name.parentElement.hidden=!join;name.disabled=!join;
    note.textContent=candidates.length?"":"All subagents are steps already. Add a subagent under Components to get another step.";
  };
  step.addEventListener("change",update);update();
}

/** Remove a step and its connections. The subagent behind it stays in the project. */
function removeStep(id) {
  const project=state.project;
  modal("Remove step",`${id} and its connections leave the workflow. The files of the agent behind it stay in the project.`,"Remove step",()=>change(project,"graph/steps/remove","POST",{name:id}));
}

/** Review one connection before writing it. */
function editConnection(edge={}) {
  const project=state.project;
  if(!project?.graph.available)return;
  const {nodes,edges}=project.graph,others=edges.filter((_,index)=>index!==edge.index);
  let source,target,route;
  const form=modal(edge.index===undefined?"Connect steps":"Edit connection",`Connections are saved to ${projectRoot(project)}.`,"Save connection",
    ()=>saveEdges(project,[...others,{source:source.value,target:target.value,route:routeValue(route.value,edge.route)}]));
  const steps=nodes.map(node=>[node.id,node.id]);
  source=select(form,"From",[["START","START · entry point"],...steps],edge.source||"START");
  target=select(form,"To",[...steps,["END","END · finish"]],edge.target||steps[0]?.[0]);
  route=field(form,"Only for this route (optional)",edge.route??"",{placeholder:"Leave empty to always continue",hint:"The step before chooses the route. START has no routes."});
  if(edge.index!==undefined)form.append(button("Remove connection",async()=>{await saveEdges(project,others);$("dialog").close();},"button secondary danger"));
}

/** Replace all connections at once. The server keeps the source of the unchanged ones. */
function saveEdges(project,edges) {
  return change(project,"graph","PUT",{edges:edges.map(({source,target,route})=>({source,target,route:route??null}))});
}

return {convertWorkflow,addStep,removeStep,editConnection,saveEdges};
}
