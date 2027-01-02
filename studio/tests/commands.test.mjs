import assert from 'node:assert/strict';
import test from 'node:test';
import {commandText,initCommand,jobCommand} from '../../internal/studio/assets/ui_packs/default/assets/commands.js';

test('company init preview retains argv, language, profile and configured pack options',()=>{
  const cli={command:['acme'],init_args:['--team','customer success']};
  assert.equal(initCommand(cli,{directory:'/tmp/Team work/',name:'agent',language:'go',profile:'example'}),"acme init '/tmp/Team work/agent' --lang go --example --team 'customer success'");
  assert.equal(initCommand(cli,{directory:'/tmp/Team work/',name:'agent',language:'zero-code',profile:'minimal'}),"acme init '/tmp/Team work/agent' --minimal --team 'customer success'");
  assert.equal(jobCommand({command:['acme'],args:['compile','/tmp/my agent'],argv:[]}),"acme compile '/tmp/my agent'");
});

test('copyable commands quote shell syntax and preserve empty arguments',()=>{
  assert.equal(commandText(['acme','run','','$(touch x)',"it's"]),`acme run '' '$(touch x)' 'it'"'"'s'`);
});

// Keep the init preview aligned with Studio's argument allowlist.
test("all SDK project previews preserve the selected language",()=>{
  for(const language of ["go","python","ts"]) {
    assert.equal(initCommand(null,{directory:"/tmp",name:"example",language}),"harnest init /tmp/example --lang "+language);
  }
});

test('a company CLI creates agents without a language or profile',()=>{
  const draft={directory:'/agents',name:'sales',language:'python',profile:'minimal'};
  assert.equal(initCommand({command:['acme'],agent_pack:true},draft),'acme init /agents/sales');
});
