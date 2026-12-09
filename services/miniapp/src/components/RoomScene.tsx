// 3D listen-room scene, ported from Parlay
// web/components/room-scene.tsx (react-three-fiber there; plain
// three.js here so the lazy chunk stays lean). Same scene:
// capsule/sphere avatars (shape by avatar, colour by outfit,
// own-ring highlight), theme palettes, WASD/arrow movement +
// tap-floor move, presence interpolation, reduced-motion snap.
// Click-to-view only — never the default route (DESIGN-UNIFY §7).
import { useEffect, useRef, useState } from "react";
import * as THREE from "three";
import type { Member, Presence } from "../lib/types";

const palettes: Record<string, [string, string, string]> = {
  midnight: ["#11152a", "#727cff", "#d7d9ff"],
  sunset: ["#2c1225", "#ff7a78", "#ffd2a1"],
  forest: ["#10251d", "#57c785", "#d6f5df"],
  default: ["#11152a", "#727cff", "#d7d9ff"],
};
const outfitColor = (outfit?: string) =>
  outfit === "coral"
    ? "#fb7185"
    : outfit === "mint"
      ? "#5eead4"
      : outfit === "gold"
        ? "#fbbf24"
        : "#a78bfa";

type Props = {
  members: Member[];
  ownId: string;
  presence: Presence[];
  theme: string;
  reduced: boolean;
  onMove(position: Presence): void;
};

export default function RoomScene(props: Props) {
  const hostRef = useRef<HTMLDivElement>(null);
  const propsRef = useRef(props);
  propsRef.current = props;
  const [webgl, setWebgl] = useState(true);

  useEffect(() => {
    try {
      const canvas = document.createElement("canvas");
      setWebgl(Boolean(canvas.getContext("webgl2") || canvas.getContext("webgl")));
    } catch {
      setWebgl(false);
    }
  }, []);

  useEffect(() => {
    if (!webgl || !hostRef.current) return;
    const host = hostRef.current;
    const { reduced } = propsRef.current;
    const palette = palettes[propsRef.current.theme] || palettes.midnight!;
    const renderer = new THREE.WebGLRenderer({
      antialias: !reduced,
      powerPreference: "high-performance",
    });
    renderer.setPixelRatio(reduced ? 1 : Math.min(window.devicePixelRatio, 1.5));
    renderer.shadowMap.enabled = !reduced;
    host.appendChild(renderer.domElement);
    const scene = new THREE.Scene();
    scene.background = new THREE.Color(palette[0]);
    scene.fog = new THREE.Fog(palette[0], 8, 17);
    const camera = new THREE.PerspectiveCamera(48, 1, 0.1, 100);
    camera.position.set(0, 6.5, 8);
    camera.lookAt(0, 0.8, 0);

    scene.add(new THREE.AmbientLight(0xffffff, 1.4));
    const sun = new THREE.DirectionalLight(0xffffff, 2);
    sun.position.set(3, 7, 4);
    sun.castShadow = !reduced;
    scene.add(sun);

    const floor = new THREE.Mesh(
      new THREE.PlaneGeometry(12, 8),
      new THREE.MeshStandardMaterial({ color: palette[0], roughness: 0.8 }),
    );
    floor.rotation.x = -Math.PI / 2;
    floor.receiveShadow = true;
    scene.add(floor);
    const tv = new THREE.Mesh(
      new THREE.BoxGeometry(5.3, 3, 0.15),
      new THREE.MeshStandardMaterial({
        color: "#08090d",
        emissive: palette[1],
        emissiveIntensity: 0.08,
      }),
    );
    tv.position.set(0, 2.3, -3.7);
    scene.add(tv);
    const sofa = new THREE.Mesh(
      new THREE.BoxGeometry(3.7, 0.35, 0.65),
      new THREE.MeshStandardMaterial({ color: palette[2], roughness: 0.5 }),
    );
    sofa.position.set(0, 0.18, -1.5);
    scene.add(sofa);

    const own: Presence = { user_id: propsRef.current.ownId, x: 0, z: 2.2, rotation: Math.PI };
    const avatars = new Map<string, THREE.Group>();
    const buildAvatar = (member: Member, isOwn: boolean) => {
      const group = new THREE.Group();
      const color = outfitColor(member.outfit);
      const shape = member.avatar === "round" ? 0 : member.avatar === "tall" ? 1 : 2;
      const body = new THREE.Mesh(
        new THREE.CapsuleGeometry(0.27, shape ? 0.55 : 0.42, 5, 10),
        new THREE.MeshStandardMaterial({ color }),
      );
      body.position.y = 1.15;
      body.castShadow = true;
      group.add(body);
      const head = new THREE.Mesh(
        new THREE.SphereGeometry(shape === 2 ? 0.34 : 0.3, 16, 12),
        new THREE.MeshStandardMaterial({ color: "#d9a47f" }),
      );
      head.position.y = 1.82;
      head.castShadow = true;
      group.add(head);
      const eye = new THREE.Mesh(
        new THREE.SphereGeometry(0.035, 8, 8),
        new THREE.MeshBasicMaterial({ color: "#15131b" }),
      );
      eye.position.set(0, 1.86, 0.27);
      group.add(eye);
      const legs = new THREE.Mesh(
        new THREE.CapsuleGeometry(0.11, 0.58, 4, 8),
        new THREE.MeshStandardMaterial({ color: "#252a3a" }),
      );
      legs.position.y = 0.55;
      legs.castShadow = true;
      group.add(legs);
      const ring = new THREE.Mesh(
        new THREE.RingGeometry(0.4, 0.48, 24),
        new THREE.MeshBasicMaterial({
          color: isOwn ? "#ffffff" : color,
          transparent: true,
          opacity: 0.75,
          side: THREE.DoubleSide,
        }),
      );
      ring.rotation.x = Math.PI / 2;
      ring.position.y = 0.12;
      group.add(ring);
      return group;
    };

    const keys = new Set<string>();
    const down = (e: KeyboardEvent) => keys.add(e.key.toLowerCase());
    const up = (e: KeyboardEvent) => keys.delete(e.key.toLowerCase());
    window.addEventListener("keydown", down);
    window.addEventListener("keyup", up);

    const raycaster = new THREE.Raycaster();
    const onPointer = (e: PointerEvent) => {
      const rect = renderer.domElement.getBoundingClientRect();
      const ndc = new THREE.Vector2(
        ((e.clientX - rect.left) / rect.width) * 2 - 1,
        -((e.clientY - rect.top) / rect.height) * 2 + 1,
      );
      raycaster.setFromCamera(ndc, camera);
      const hit = raycaster.intersectObject(floor)[0];
      if (!hit) return;
      own.x = THREE.MathUtils.clamp(hit.point.x, -4.8, 4.8);
      own.z = THREE.MathUtils.clamp(hit.point.z, -2.8, 3.8);
      own.rotation = Math.atan2(hit.point.x - own.x, hit.point.z - own.z);
      propsRef.current.onMove({ ...own });
    };
    renderer.domElement.addEventListener("pointerdown", onPointer);

    const resize = () => {
      const w = host.clientWidth || 1;
      const h = host.clientHeight || 1;
      renderer.setSize(w, h);
      camera.aspect = w / h;
      camera.updateProjectionMatrix();
    };
    resize();
    const observer = new ResizeObserver(resize);
    observer.observe(host);

    let frame = 0;
    let last = performance.now();
    const tick = (now: number) => {
      frame = requestAnimationFrame(tick);
      const delta = Math.min((now - last) / 1000, 0.05);
      last = now;
      const p = propsRef.current;
      // Keyboard movement (WASD / arrows), same bounds as Parlay.
      const dx =
        Number(keys.has("d") || keys.has("arrowright")) -
        Number(keys.has("a") || keys.has("arrowleft"));
      const dz =
        Number(keys.has("s") || keys.has("arrowdown")) -
        Number(keys.has("w") || keys.has("arrowup"));
      if (dx || dz) {
        const length = Math.hypot(dx, dz) || 1;
        const speed = Math.min(delta, 0.05) * 3;
        own.x = THREE.MathUtils.clamp(own.x + (dx / length) * speed, -4.8, 4.8);
        own.z = THREE.MathUtils.clamp(own.z + (dz / length) * speed, -2.8, 3.8);
        own.rotation = Math.atan2(dx, dz);
        p.onMove({ ...own });
      }
      // Sync avatar groups with members.
      const seen = new Set<string>();
      const positions = new Map(p.presence.map((x) => [String(x.user_id), x]));
      p.members.forEach((member, index) => {
        const id = String(member.user_id);
        seen.add(id);
        let group = avatars.get(id);
        if (!group) {
          group = buildAvatar(member, id === p.ownId);
          avatars.set(id, group);
          scene.add(group);
        }
        const fallback: Presence = {
          user_id: id,
          x: (index - (p.members.length - 1) / 2) * 1.2,
          z: 1.3 + (index % 2) * 0.8,
          rotation: Math.PI,
        };
        const target = id === p.ownId ? own : positions.get(id) || fallback;
        const amount = p.reduced ? 1 : Math.min(1, delta * 9);
        group.position.x = THREE.MathUtils.lerp(group.position.x, target.x, amount);
        group.position.z = THREE.MathUtils.lerp(group.position.z, target.z, amount);
        group.rotation.y = THREE.MathUtils.lerp(group.rotation.y, target.rotation, amount);
      });
      for (const [id, group] of avatars) {
        if (!seen.has(id)) {
          scene.remove(group);
          avatars.delete(id);
        }
      }
      renderer.render(scene, camera);
    };
    frame = requestAnimationFrame(tick);

    return () => {
      cancelAnimationFrame(frame);
      observer.disconnect();
      window.removeEventListener("keydown", down);
      window.removeEventListener("keyup", up);
      renderer.domElement.removeEventListener("pointerdown", onPointer);
      renderer.dispose();
      host.removeChild(renderer.domElement);
    };
  }, [webgl]);

  if (!webgl)
    return (
      <div className="yt-empty">
        <div>
          <p className="yt-empty-title">Lightweight room view</p>
          <p className="muted small">
            3D is unavailable on this device. Room and playback controls still work.
          </p>
        </div>
      </div>
    );
  return <div ref={hostRef} className="scene-host" />;
}
